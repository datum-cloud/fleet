package httpsboot

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// SiteNamePattern is the form of a site's name in the site token file, which
// the BootWindow CRD repeats.
const SiteNamePattern = `^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`

var siteName = regexp.MustCompile(SiteNamePattern)

// SiteDroppedMessage refuses an open whose store kept the window without its
// site.
const SiteDroppedMessage = "the window store dropped the window's site: apply the BootWindow CRD that carries spec.site before a site uses a token of its own"

// callerToken is one accepted evidence token, kept as its SHA-256, and the
// site that holds it. The shared token's site is empty.
type callerToken struct {
	site   string
	digest [sha256.Size]byte
}

// callerTokens is one immutable set of accepted tokens.
type callerTokens []callerToken

func newCallerToken(site string, token []byte) (callerToken, error) {
	if len(token) < MinTokenLength || bytes.ContainsAny(token, " \t\r\n") {
		return callerToken{}, fmt.Errorf("httpsboot: the evidence token must be at least %d non-space characters", MinTokenLength)
	}
	return callerToken{site: site, digest: sha256.Sum256(token)}, nil
}

// identify returns the site whose token the Authorization header carries. It
// compares the header with every token in constant time, so the time it takes
// says neither which one matched nor how close a wrong one came.
func (t callerTokens) identify(authorization string) (site string, ok bool) {
	presented, bearer := strings.CutPrefix(authorization, "Bearer ")
	digest := sha256.Sum256([]byte(presented))
	for _, token := range t {
		if subtle.ConstantTimeCompare(digest[:], token.digest[:]) == 1 {
			site, ok = token.site, bearer
		}
	}
	return site, ok
}

// EvidenceTokens are the tokens the evidence and window routes accept, read
// from two files: one token shared by every site that has none of its own,
// and the tokens of single sites. Either file may be absent. The site file
// holds one "<site> <token>" on each line, with blank lines and lines that
// start with # left out. A site may have several lines, so that its new token
// is accepted before its old one is taken away.
type EvidenceTokens struct {
	sharedFile, sitesFile string
	event                 func(map[string]string)
	current               atomic.Pointer[callerTokens]

	mu       sync.Mutex
	rejected string
}

// NewEvidenceTokens reads the files once and fails if either does not
// validate or neither holds a token. event receives each later change and
// refusal, never a token; it may be nil.
func NewEvidenceTokens(sharedFile, sitesFile string, event func(map[string]string)) (*EvidenceTokens, error) {
	if event == nil {
		event = func(map[string]string) {}
	}
	t := &EvidenceTokens{sharedFile: sharedFile, sitesFile: sitesFile, event: event}
	tokens, err := t.read()
	if err != nil {
		return nil, err
	}
	t.current.Store(&tokens)
	return t, nil
}

// readOptional returns nil for a file that does not exist.
func readOptional(path, what string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("httpsboot: the " + what + " is unreadable")
	}
	// An empty file is not an absent one.
	return append([]byte{}, data...), nil
}

// read reads both files. Its errors name a line by its number and never
// quote one, because any line may hold a token.
func (t *EvidenceTokens) read() (callerTokens, error) {
	shared, err := readOptional(t.sharedFile, "evidence token")
	if err != nil {
		return nil, err
	}
	sites, err := readOptional(t.sitesFile, "site token file")
	if err != nil {
		return nil, err
	}
	var tokens callerTokens
	if shared != nil {
		token, err := newCallerToken("", bytes.TrimSpace(shared))
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	lines := bufio.NewScanner(bytes.NewReader(sites))
	number := 0
	for lines.Scan() {
		number++
		line := strings.TrimSpace(lines.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !siteName.MatchString(fields[0]) {
			return nil, fmt.Errorf("httpsboot: line %d of the site token file is not a site name and a token", number)
		}
		token, err := newCallerToken(fields[0], []byte(fields[1]))
		if err != nil {
			return nil, fmt.Errorf("line %d of the site token file: %w", number, err)
		}
		if slices.ContainsFunc(tokens, func(other callerToken) bool { return other.digest == token.digest }) {
			return nil, fmt.Errorf("httpsboot: line %d of the site token file repeats another line's token or the shared one", number)
		}
		tokens = append(tokens, token)
	}
	if lines.Err() != nil {
		return nil, fmt.Errorf("httpsboot: line %d of the site token file is too long", number+1)
	}
	if len(tokens) == 0 {
		return nil, errors.New("httpsboot: neither the evidence token file nor the site token file holds a token")
	}
	return tokens, nil
}

// Refresh reads the files again and accepts what they hold now. When they do
// not validate, the tokens read before stay accepted and the refusal is
// reported once.
func (t *EvidenceTokens) Refresh() {
	t.mu.Lock()
	defer t.mu.Unlock()
	tokens, err := t.read()
	if err != nil {
		if t.rejected != err.Error() {
			t.rejected = err.Error()
			t.event(map[string]string{"event": "evidence-tokens-rejected", "reason": t.rejected})
		}
		return
	}
	t.rejected = ""
	if slices.Equal(tokens, *t.current.Load()) {
		return
	}
	t.current.Store(&tokens)
	event := t.Describe()
	event["event"] = "evidence-tokens-loaded"
	t.event(event)
}

// Describe names the sites that have a token of their own and says whether
// the shared token is accepted, for an event.
func (t *EvidenceTokens) Describe() map[string]string {
	var sites []string
	shared := false
	for _, token := range *t.current.Load() {
		if token.site == "" {
			shared = true
		} else {
			sites = append(sites, token.site)
		}
	}
	slices.Sort(sites)
	return map[string]string{"evidenceSites": strings.Join(slices.Compact(sites), ","), "sharedEvidenceToken": strconv.FormatBool(shared)}
}

func (t *EvidenceTokens) identify(authorization string) (string, bool) {
	return t.current.Load().identify(authorization)
}
