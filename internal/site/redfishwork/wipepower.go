package redfishwork

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// wipeBMCWait is how long a wipe waits for a BMC that stops answering once
// every disk is wiped, from the first request it does not answer. The wipe
// holds the Device meanwhile, and with it the reset that could bring the BMC
// back.
const wipeBMCWait = 30 * time.Minute

// wipeBriefGap is the longest gap in the BMC's answers that counts for
// nothing: a server cannot boot and run anything in it.
const wipeBriefGap = time.Minute

// wipePower shows a wiped server off. It keeps the last power reading, so
// that a gap in the readings longer than wipeBriefGap counts against the wipe
// unless the BMC's LastResetTime shows that the server was not reset or
// started in it.
type wipePower struct {
	core    HTTPSInstall
	work    *site.Work
	observe time.Duration
	retry   offRetry
	brief   time.Duration
	// repeats is how long a request that failed is repeated, past any wait
	// for the server to turn itself off, before its gap is no longer brief.
	repeats time.Duration
	// waited is true once retry's end is set by the first gap that is not
	// brief. Later ones get no time of their own.
	waited bool

	// wiped is true once every disk is wiped. Before it, readings are only
	// kept.
	wiped bool
	last  redfish.Power
	known bool
	// answered is when the BMC last answered, as far as this process read
	// it. It is not read while an installer erases.
	answered time.Time
	// gap is true while a request failed since the last reading, and gaps
	// counts them. failed is when the first one of the gap did. long is true
	// once the gap is not brief, and longs counts those.
	gap, long   bool
	failed      time.Time
	gaps, longs int
	// off is true once the server was shown off, and lost once a reading
	// left open what the server did.
	off, lost bool
	// untouched is true for a server this process first read after the wipe
	// ended. It is waited for to turn itself off, and is sent nothing.
	untouched bool
	// reason says why the server could not be shown off.
	reason string

	// step, when set, is the progress step that a wait for the BMC gives a
	// deadline.
	step string
	// silent, when set, runs at each unanswered request until it succeeds.
	silent func(context.Context) error
}

func (k HTTPSInstall) newWipePower(work *site.Work, observe, first, brief time.Duration) *wipePower {
	if first <= 0 {
		first = burnInOffRetry
	}
	if brief <= 0 {
		brief = wipeBriefGap
	}
	return &wipePower{core: k, work: work, observe: observe, brief: brief, repeats: observe,
		retry: offRetry{now: k.now, until: work.Deadline.Add(-burnInCleanupAllowance), delay: first, longest: burnInOffRetryGrowth * first}}
}

var (
	errPowerUnaccounted = errors.New("the server is not shown to have stayed off")
	errBMCSilent        = errors.New("the BMC does not answer")
)

// start begins the readings that follow other requests, all of them answered,
// or a time in which the BMC was not read.
func (p *wipePower) start() {
	if !p.gap {
		p.answered = p.core.now()
	}
}

// ranUntil records that the installer reported the wipe after at. The server
// ran the installer until then, whatever the BMC answered.
func (p *wipePower) ranUntil(at time.Time) {
	if at.After(p.answered) {
		p.answered = at
	}
}

// isBrief reports whether an answer now ends the gap as a brief one.
func (p *wipePower) isBrief() bool {
	return !p.long && p.core.now().Sub(p.answered) <= p.brief
}

// answer records an answer that says nothing of the server's power.
func (p *wipePower) answer() {
	if p != nil && p.isBrief() {
		p.gap, p.answered = false, p.core.now()
	}
}

// before keeps a reading taken before every disk is wiped. Only a server
// that reads on closes a gap: the caller passes the reading that shows the
// wiped server off to note.
func (p *wipePower) before(power redfish.Power, err error) {
	switch {
	case err != nil:
		p.missed(err)
	case power.State == "On":
		p.last, p.known, p.gap, p.long, p.answered = power, true, false, false, p.core.now()
	}
}

// missed records a request that failed.
func (p *wipePower) missed(err error) {
	if p == nil || err == nil {
		return
	}
	if !p.gap {
		p.failed = p.core.now()
	}
	p.gap = true
	p.gaps++
}

func (p *wipePower) lose(reason string) error {
	p.lost, p.reason = true, reason
	return errPowerUnaccounted
}

// note takes a reading of the wiped server, and fails when the server may
// have run since the last one.
func (p *wipePower) note(power redfish.Power) error {
	switch {
	case p.lost:
		return errPowerUnaccounted
	case p.off && power.State != "Off":
		return p.lose("it no longer read off after it was shown off")
	case !p.gap, p.isBrief():
	case !p.known || p.last.LastResetTime.IsZero() || power.LastResetTime.IsZero():
		return p.lose("the BMC stopped answering for a while and reports no last reset time that would show the server stayed as it was")
	case !power.LastResetTime.Equal(p.last.LastResetTime):
		return p.lose("the BMC stopped answering for a while, and the server's last reset time changed meanwhile")
	}
	if p.long && p.step != "" {
		p.work.Report(p.step, nil)
	}
	p.last, p.known, p.gap, p.long, p.off, p.answered = power, true, false, false, power.State == "Off", p.core.now()
	return nil
}

// unanswered takes a power read that failed and waits before the next one.
// While the gap is brief, and until tolerated, that is the next poll. Then a
// BMC that refused the read fails at once, and so does a gap that no later
// reading could account for. Any other is waited for as retry allows.
func (p *wipePower) unanswered(ctx context.Context, err error, tolerated time.Time) error {
	p.missed(err)
	now, end := p.core.now(), p.answered.Add(p.brief)
	if tolerated.Before(end) {
		end = tolerated
	}
	if !p.long && now.Before(end) {
		return sleep(ctx, min(p.core.poll(), end.Sub(now)))
	}
	if !redfish.Unrenderable(err) {
		return err
	}
	if !p.long {
		p.long = true
		p.longs++
	}
	if !p.waited {
		p.waited = true
		if end := p.failed.Add(wipeBMCWait); end.Before(p.retry.until) {
			p.retry.until = end
		}
	}
	if p.silent != nil && p.silent(ctx) == nil {
		p.silent = nil
	}
	if !p.known || p.last.LastResetTime.IsZero() {
		p.reason = "the BMC stopped answering, and it reports no last reset time that would show the server stayed as it was"
		return errors.Join(errBMCSilent, err)
	}
	if p.step != "" {
		p.work.Report(p.step, &p.retry.until)
	}
	again, stopped := p.retry.again(ctx)
	switch {
	case stopped != nil:
		return stopped
	case !again:
		p.reason = "the BMC stopped answering and did not answer again in time"
		return errors.Join(errBMCSilent, err)
	}
	return nil
}

// showOff waits up to wait for the server to turn itself off, then sends
// ForceOff and reads the power state back. ForceOff is never sent while the
// BMC does not answer, to a server that was shown off or may have been
// started again, or once a newer operation holds the Device.
func (p *wipePower) showOff(ctx context.Context, wait time.Duration) error {
	end := p.core.now().Add(wait)
	var sentErr error
	var tolerated time.Time
	for sent := false; ; {
		power, err := conn(p.work).Observe(ctx)
		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case err == nil:
			if p.long {
				sent, end = false, p.core.now()
			}
			tolerated = time.Time{}
			if err := p.note(power); err != nil || power.State == "Off" {
				return err
			}
		case errors.Is(err, redfish.ErrIdentity):
			return err
		default:
			if tolerated.IsZero() {
				tolerated = end.Add(p.core.poll())
				if now := p.core.now(); !sent && now.After(end) {
					tolerated = now.Add(p.core.poll())
				}
				if !sent {
					tolerated = tolerated.Add(p.repeats)
				}
			}
			if err := p.unanswered(ctx, err, tolerated); err != nil {
				return errors.Join(sentErr, err)
			}
			continue
		}
		switch {
		case p.core.now().Before(end):
			if err := sleep(ctx, p.core.poll()); err != nil {
				return err
			}
		case sent:
			return errors.Join(sentErr, errors.New("power off not observed"))
		case p.untouched:
			return p.lose("it still read on when this site process took the wipe over, and may have been started again")
		case superseded(p.work):
			return errors.New("a newer operation holds the Device")
		default:
			sentErr = conn(p.work).Reset(ctx, "ForceOff")
			sent, end = true, p.core.now().Add(p.observe)
		}
	}
}

// sameServer reads the identity of the server that was shown off. It repeats
// a read that failed or is incomplete at each power poll for up to
// releaseIdentityWait, which starts again after a gap that was not brief, but
// never past retry's end.
// After each read it reads the power, so the server was still off once its
// identity was read, and an identity read before a gap is read again. notOff words the error of a server that is not
// shown off.
func (p *wipePower) sameServer(ctx context.Context, when string, notOff func(error) error) error {
	var until time.Time
	for {
		gaps, longs := p.gaps, p.longs
		again, err := p.core.identity(ctx, p.work, when)
		if err != nil && (!again || ctx.Err() != nil) {
			return err
		}
		if err != nil && redfish.Unrenderable(err) {
			p.missed(err)
		} else {
			p.start()
		}
		switch stopped := p.showOff(ctx, 0); {
		case stopped == nil:
		case err != nil && !redfish.Unrenderable(err) && errors.Is(stopped, redfish.ErrIdentity):
			// The System page leaves out the UUID as the identity did, or
			// reports another one, which the next identity read tells.
			p.missed(stopped)
		default:
			return notOff(stopped)
		}
		if err == nil && p.gaps == gaps {
			return nil
		}
		if until.IsZero() || p.longs != longs {
			until = p.core.now().Add(min(releaseIdentityWait, p.retry.until.Sub(p.core.now())))
			if p.longs != longs {
				continue
			}
		}
		if !p.core.now().Before(until) {
			if err == nil {
				p.reason = "the BMC kept failing to answer while the server's identity was read"
				return notOff(errBMCSilent)
			}
			return err
		}
		if stopped := sleep(ctx, p.core.powerPoll()); stopped != nil {
			return cmp.Or(err, stopped)
		}
	}
}

// identity compares the serial number and system UUID the BMC reports with
// the ones the Device records. again says that a later read may differ: the
// BMC did not answer, or left out part of the identity.
func (k HTTPSInstall) identity(ctx context.Context, work *site.Work, when string) (again bool, err error) {
	another := &site.Cause{Message: "the BMC reports another serial number or system UUID " + when + " than the Device records"}
	unread := &site.Cause{Message: "the server's identity could not be read " + when}
	hardware, err := conn(work).BMC.Hardware(ctx, conn(work).System)
	if err != nil {
		unread.Err = err
		return true, unread
	}
	serial := strings.TrimSpace(work.Snapshot.Extra[custody.SnapshotSerialNumber])
	sameUUID := strings.EqualFold(hardware.UUID, work.Snapshot.SystemUUID)
	sameSerial := serial == "" || strings.EqualFold(hardware.SerialNumber, serial) || strings.EqualFold(hardware.SKU, serial)
	switch {
	case sameUUID && sameSerial:
		return false, nil
	case !sameUUID && hardware.UUID != "", !sameSerial && hardware.SerialNumber != "" && (!sameUUID || hardware.SKU != ""):
		return false, another
	case !sameSerial && hardware.SerialNumber != "":
		return true, another
	}
	unread.Err = errors.New("the BMC reports no system UUID, no serial number or no SKU")
	return true, unread
}

// leave reports whether the undo of a failed wipe must leave the power as it
// is: the server may have been started since it was wiped, and run for
// someone else. Once it was shown off, or after a gap, only a reading that
// accounts for the time since says otherwise.
func (p *wipePower) leave(ctx context.Context) bool {
	if p == nil || !p.wiped || (!p.off && !p.gap && !p.lost) {
		return false
	}
	if !p.lost {
		power, err := conn(p.work).Observe(ctx)
		return err != nil || p.note(power) != nil
	}
	return true
}

// left says why the undo left the power as it is.
func (p *wipePower) left() string {
	if p.lost {
		return "the server may have been started again since it was wiped, so its power was left as it is"
	}
	return "the BMC still does not answer, so the server was sent nothing and may still be running"
}

func (p *wipePower) why() string {
	if p.reason == "" {
		return ""
	}
	return ": " + p.reason
}
