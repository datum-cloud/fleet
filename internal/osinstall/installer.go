// Package osinstall is fleet-install, the installer the HTTPS OS install
// boots on a server. It fetches its config, proves it runs on the admitted
// server and finds exactly the admitted disk, writes a verified OS image to
// that disk, seeds the installed OS's first-boot report, creates the UEFI
// boot entry, reports, and powers off. The config is not single use: the
// endpoint serves it again to the same capability from the same address
// until the installer posts its first status, so a fetch whose answer was
// lost is sent again.
//
// Every check that can refuse an install runs before the target disk is
// opened for writing. All host effects go through Runner, Host, the HTTP
// clients and the directories on Installer, so tests run the whole
// decision logic without a disk.
package osinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

// Installer runs one install.
type Installer struct {
	// Sys reads /sys, /proc and /dev, rooted at the host's /.
	Sys  fs.FS
	Run  Runner
	Host Host
	// BootRoot is the boot root baked into the installer image. It is the
	// only trust for fetching config.json.
	BootRoot []byte
	// Dial, when set, dials every connection.
	Dial DialFunc
	// Image fetches the OS image.
	Image *http.Client
	// ResolvConf is the resolver configuration the DHCP hook writes. An
	// image host that is a name is refused when it lists no nameserver.
	// Empty skips the check.
	ResolvConf string
	// LeaseLost is the file the DHCP hook creates once the boot NIC's
	// lease is lost. Empty skips the check.
	LeaseLost string
	// StageDir gets a tmpfs holding the image; TargetDir and ESPDir are
	// where the installed root and ESP are mounted.
	StageDir  string
	TargetDir string
	ESPDir    string
	Log       io.Writer
	// Sleep waits between retries; nil uses a timer.
	Sleep func(context.Context, time.Duration) error
	// Now is the clock that bounds the image download; nil is time.Now.
	Now func() time.Time
	// AfterFunc arms the image body's idle timer; nil is time.AfterFunc.
	AfterFunc func(d time.Duration, fn func()) (stop func() bool)

	rootMounted     bool
	bootstrapSeeded bool
	written         writtenDisk
	efiBefore       efiState
	bootTouched     bool
	windowImage     *http.Client
	overwritten     []httpsboot.OverwrittenMember
}

// writtenDisk is the target and image once the image is on the disk.
type writtenDisk struct {
	target disk
	image  stagedImage
}

func (in *Installer) logf(format string, args ...any) {
	if in.Log != nil {
		fmt.Fprintf(in.Log, "fleet-install: "+format+"\n", args...)
	}
}

func (in *Installer) sleep(ctx context.Context, d time.Duration) error {
	if in.Sleep != nil {
		return in.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ErrNoStatus wraps a failure from before the installer had a trusted
// status URL, so it could post nothing.
var ErrNoStatus = errors.New("no status URL")

// Install runs the install the kernel command line names. On success it
// posts written and powers the machine off. On a refusal after the config
// is read it posts failed with the refusal's code and returns the refusal;
// the caller halts. A refusal after the disk may hold the report token is
// posted only once the disk has been disarmed.
func (in *Installer) Install(ctx context.Context, cmdline string) error {
	configURL, bootMAC, err := httpsboot.ParseCmdline(cmdline)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	client, err := EndpointClient(in.BootRoot, in.Dial)
	if err != nil {
		return fmt.Errorf("%w: the baked boot root: %w", ErrNoStatus, err)
	}
	body, asked, err := in.fetchConfigBody(ctx, client, configURL)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	switch version, _ := httpsboot.ConfigVersion(body); version {
	case httpsboot.WipeConfigVersion:
		return in.runWipe(ctx, client, configURL, body)
	case httpsboot.EraseConfigVersion:
		return in.runErase(ctx, client, configURL, body, asked)
	}
	config, err := installConfig(body, configURL)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	if location, err := url.Parse(config.Image.URL); err == nil {
		if _, file, ok := httpsboot.ParseWindowPath(location.Path); ok && file == httpsboot.WindowOSImage {
			if in.windowImage, err = WindowImageClient(in.BootRoot, in.Dial); err != nil {
				return fmt.Errorf("%w: the baked boot root: %w", ErrNoStatus, err)
			}
		}
	}
	in.logf("operation %s: started", config.Operation)
	if err := in.postStatus(ctx, client, config.Status.URL, httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}, shortRetry); err != nil {
		return refuse(CodeStatusUnreachable, err)
	}
	if err := in.install(ctx, config, bootMAC); err != nil {
		code := RefusalCode(err)
		in.logf("operation %s: failed %s: %v", config.Operation, code, err)
		if postErr := in.postStatus(ctx, client, config.Status.URL, httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code, Conflict: RefusalConflict(err)}, shortRetry); postErr != nil {
			in.logf("post failed status: %v", postErr)
		}
		return err
	}
	written := httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Overwritten: in.overwritten}
	if config.Bootstrap != nil {
		written.Bootstrap = config.Bootstrap.Digest
	}
	if err := in.postStatus(ctx, client, config.Status.URL, written, writtenRetry); err != nil {
		if errors.Is(err, errStatusConflict) {
			in.logf("operation %s: written, but the endpoint already holds a final state or the installed OS's report; leaving the disk as written: %v", config.Operation, err)
			return refuse(CodeWrittenConflict, err)
		}
		in.logf("operation %s: written, but the endpoint did not take it: %v", config.Operation, err)
		if disarmErr := in.disarm(ctx, in.written.target, in.written.image); disarmErr != nil {
			in.logf("disarm failed: %v", disarmErr)
			return refuse(CodeWrittenUnreachable, fmt.Errorf("%w; and disarming failed: %v", err, disarmErr))
		}
		return refuse(CodeWrittenUnreachable, err)
	}
	in.logf("operation %s: written; powering off", config.Operation)
	return in.Host.PowerOff()
}

// sameRoot refuses unless the config's trust root is the boot root baked
// into the installer.
func sameRoot(baked []byte, configured string) error {
	want, err := httpsboot.Root(baked)
	if err != nil {
		return err
	}
	got, err := httpsboot.Root([]byte(configured))
	if err != nil {
		return err
	}
	if !bytes.Equal(want.Raw, got.Raw) {
		return errors.New("the config's trustPEM is not the boot root baked into the installer")
	}
	return nil
}

// install runs the checks in order, then the writes. Nothing before
// writeImage writes to any disk, and once seed may have put the report
// token on the disk, any failure disarms the disk before it returns.
func (in *Installer) install(ctx context.Context, config httpsboot.InstallConfig, bootMAC string) error {
	if err := sameRoot(in.BootRoot, config.TrustPEM); err != nil {
		return refuse(CodeTrustMismatch, err)
	}
	userData, err := bootstrapUserData(config.Bootstrap)
	if err != nil {
		return err
	}
	uuid, err := systemUUID(in.Sys)
	if err != nil {
		return refuse(CodeSystemUUID, err)
	}
	if uuid != config.SystemUUID {
		return refuse(CodeWrongServer, fmt.Errorf("this server is %s, not %s", uuid, config.SystemUUID))
	}
	if _, err := fs.Stat(in.Sys, "sys/firmware/efi"); err != nil {
		return refuse(CodeNotUEFI, errors.New("the installer did not boot in UEFI mode"))
	}
	efiBefore, err := in.readEFI(ctx)
	if err != nil {
		return refuse(CodeEFIVars, err)
	}
	in.efiBefore = efiBefore
	target, stale, err := checkTarget(ctx, in.Sys, in.Run, config.TargetDisk.Serial, config.TargetDisk.MinBytes)
	if err != nil {
		return err
	}
	in.logf("target %s, serial %s, %d bytes", target.Path(), target.Serial, target.SizeBytes)
	image, err := in.stageImage(ctx, config.Image.URL, config.Image.Digest, target)
	if err != nil {
		return err
	}
	in.logf("image verified %s", config.Image.Digest)
	if image.Layout.Family == familyTalos && userData != nil {
		return refuse(CodeBootstrapNoCloudInit, errors.New("a Talos image takes no cloud-init user data"))
	}
	if err := checkCollisions(ctx, in.Run, target, image.Layout, stale); err != nil {
		return err
	}
	again, stale, err := checkTarget(ctx, in.Sys, in.Run, config.TargetDisk.Serial, config.TargetDisk.MinBytes)
	if err != nil {
		return err
	}
	if again != target {
		return refuse(CodeDiskChanged, fmt.Errorf("the target changed from %+v to %+v", target, again))
	}
	if err := in.checkLease(); err != nil {
		return err
	}
	for _, member := range stale {
		in.logf("overwriting stale %s %s, UUID %s%s, with every member on the target", member.Type, member.Device, member.UUID, ofVolume(member.Volume))
	}
	if err := in.writeImage(ctx, image, target, config.Image.Digest, stale); err != nil {
		return err
	}
	in.overwritten = overwritten(stale)
	in.written = writtenDisk{target: target, image: image}
	if err := in.seed(ctx, config, bootMAC, userData, target, image); err != nil {
		return in.disarmAfter(ctx, err)
	}
	if userData != nil {
		if err := in.readBackUserData(ctx, userData, target, image); err != nil {
			return in.disarmAfter(ctx, err)
		}
	}
	if err := in.createBootEntry(ctx, target, image, efiBefore); err != nil {
		return in.disarmAfter(ctx, err)
	}
	in.Host.Sync()
	return nil
}

// disarmAfter disarms the written disk and returns cause, noting in it a
// disarm that failed.
func (in *Installer) disarmAfter(ctx context.Context, cause error) error {
	if err := in.disarm(ctx, in.written.target, in.written.image); err != nil {
		return refuse(RefusalCode(cause), fmt.Errorf("%w; and disarming failed: %v", cause, err))
	}
	return cause
}
