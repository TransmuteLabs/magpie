package update

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/filelock"
)

// SigningConfig is local to this computer. It is deliberately outside Settings
// and backup.Collect: another computer does not have this private key.
type SigningConfig struct {
	Version     int              `json:"version"`
	Revision    string           `json:"revision"`
	Fingerprint string           `json:"fingerprint"`
	Team        string           `json:"team"`
	BundleID    string           `json:"bundleID"`
	Feed        string           `json:"feed"`
	Bootstrap   *signingSnapshot `json:"bootstrap,omitempty"`
}

// SigningIdentity names a certificate whose private key is in the keychain.
// Fingerprint, rather than Name or Team, selects the key.
type SigningIdentity struct {
	Fingerprint string
	Name        string
	Team        string
	Expires     time.Time
}

type signingSnapshot struct {
	Identifier  string   `json:"identifier"`
	Team        string   `json:"team,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Requirement string   `json:"requirement"`
	Hashes      []string `json:"hashes"`
	Adhoc       bool     `json:"adhoc"`
}

type signingReceipt struct {
	Version   int             `json:"version"`
	Policy    string          `json:"policy"`
	Feed      string          `json:"feed"`
	Installed signingSnapshot `json:"installed"`
	Payload   signingSnapshot `json:"payload"`
}

const signingReceiptVersion = 2

// ErrSigningStale means a cached download cannot be installed under the current
// signing policy. Callers must prepare a new download, not ask for elevation.
var ErrSigningStale = errors.New("local signing policy or staged app changed; download the update again")

func signingPath() string { return filepath.Join(appdir.Config(), "update-signing.json") }
func receiptPath(staged string) string {
	return filepath.Join(filepath.Dir(staged), "local-signing.json")
}

// Signing returns the saved policy, or nil when local signing is disabled.
// An unreadable or malformed policy is never treated as disabled.
func Signing() (*SigningConfig, error) {
	var c SigningConfig
	if err := readSigningJSON(signingPath(), &c); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("local update signing: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("local update signing: %w", err)
	}
	return &c, nil
}

func fingerprint(s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 20 {
		return "", errors.New("use the complete 40-hex code-signing certificate fingerprint")
	}
	return s, nil
}

func (c SigningConfig) validate() error {
	fp, err := fingerprint(c.Fingerprint)
	if err != nil || fp != c.Fingerprint || c.Version != 1 || c.Team == "" || c.BundleID == "" {
		return errors.New("invalid update-signing.json identity or format")
	}
	r, err := hex.DecodeString(c.Revision)
	if err != nil || len(r) != 16 {
		return errors.New("invalid update-signing.json revision")
	}
	feed, err := url.Parse(c.Feed)
	if err != nil || feed.Hostname() == "" || feed.User != nil || (feed.Scheme != "http" && feed.Scheme != "https") || c.Feed == siteFeed {
		return errors.New("invalid update-signing.json feed")
	}
	if c.Bootstrap != nil && (!c.Bootstrap.Adhoc || c.Bootstrap.Identifier != c.BundleID || len(c.Bootstrap.Hashes) == 0) {
		return errors.New("invalid local signing bootstrap")
	}
	return nil
}

func signingFeed(feed string) error {
	u, err := url.Parse(feed)
	if err != nil || !httpsSigningURL(u) || feed == siteFeed {
		return errors.New("local signing requires an explicitly configured custom HTTPS MAGPIE_UPDATE_FEED without URL credentials")
	}
	return nil
}

func httpsSigningURL(address *url.URL) bool {
	return address != nil && address.Scheme == "https" && address.Hostname() != "" && address.User == nil
}

func verifiedFeedTLS(response *http.Response) bool {
	return response != nil && response.TLS != nil && len(response.TLS.VerifiedChains) != 0
}

func getSigningFeed(request *http.Request) (*http.Response, error) {
	verifiedHTTPS := errors.New("local signing requires verified HTTPS at every hop of the update feed")
	if !httpsSigningURL(request.URL) {
		return nil, verifiedHTTPS
	}
	direct := *client
	checkRedirect := direct.CheckRedirect
	direct.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !httpsSigningURL(next.URL) || !verifiedFeedTLS(next.Response) {
			return verifiedHTTPS
		}
		if checkRedirect != nil {
			return checkRedirect(next, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	response, err := direct.Do(request)
	if errors.Is(err, verifiedHTTPS) {
		return nil, verifiedHTTPS
	}
	if err != nil {
		return nil, err
	}
	if !verifiedFeedTLS(response) {
		response.Body.Close()
		return nil, verifiedHTTPS
	}
	return response, nil
}

func readSigningJSON(path string, out any) error {
	s, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !s.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeSigningJSON(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		if err := f.Close(); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	s, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !s.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return edit.WriteAtomic(path, append(b, '\n'))
}

func signingLock() (func(), error) {
	if runtime.GOOS != "darwin" {
		return func() {}, nil
	}
	unlock, held := filelock.Lock(signingPath()+".lock", filelock.Wait)
	if !held {
		return nil, errors.New("cannot lock update signing; another update may still be running")
	}
	return unlock, nil
}

// DisableSigning explicitly disables the policy. Already signed downloads must
// be staged again; their receipts are not accepted with a different policy.
func DisableSigning() error {
	unlock, err := signingLock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(signingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func policyDigest(c *SigningConfig) string {
	b, _ := json.Marshal(c)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func newSigningConfig(id SigningIdentity, installed signingSnapshot, feed string) (*SigningConfig, error) {
	var revision [16]byte
	if _, err := rand.Read(revision[:]); err != nil {
		return nil, err
	}
	c := &SigningConfig{Version: 1, Revision: hex.EncodeToString(revision[:]), Fingerprint: id.Fingerprint,
		Team: id.Team, BundleID: installed.Identifier, Feed: feed}
	if installed.Adhoc {
		c.Bootstrap = &installed
	} else if err := matchesSigningPin(c, installed); err != nil {
		return nil, err
	}
	return c, c.validate()
}

func matchesSigningPin(c *SigningConfig, s signingSnapshot) error {
	if s.Adhoc || s.Fingerprint != c.Fingerprint || s.Team != c.Team || s.Identifier != c.BundleID {
		return errors.New("app certificate, team or bundle identifier differs from the pinned signing identity")
	}
	if s.Requirement == "" || strings.Contains(strings.ToLower(s.Requirement), "cdhash") {
		return errors.New("the signed app has no stable designated requirement")
	}
	return nil
}

func authorizeInstalled(c *SigningConfig, s signingSnapshot) error {
	if s.Adhoc {
		if c.Bootstrap == nil || !reflect.DeepEqual(s, *c.Bootstrap) {
			return errors.New("the installed ad-hoc app differs from the enrolled bootstrap app; select the signing identity again")
		}
		return nil
	}
	return matchesSigningPin(c, s)
}

func prepareSigning(ctx context.Context, rel *Release, bundle, app string, c *SigningConfig) error {
	if c == nil {
		return sameSigner(ctx, bundle, app)
	}
	if err := signingFeed(c.Feed); err != nil {
		return err
	}
	if os.Getenv("MAGPIE_UPDATE_FEED") != c.Feed || Feed() != c.Feed || rel.originFeed != c.Feed {
		return errors.New("the release was not obtained from the pinned update feed; check for updates again")
	}
	if err := rel.verify(); err != nil {
		return err
	}
	installed, payload, err := signLocalApp(ctx, c, bundle, app)
	if err != nil {
		return err
	}
	current, err := Signing()
	if err != nil {
		return err
	}
	if current == nil || policyDigest(current) != policyDigest(c) || Feed() != c.Feed {
		return ErrSigningStale
	}
	return writeSigningJSON(receiptPath(app), signingReceipt{Version: signingReceiptVersion, Policy: policyDigest(c), Feed: c.Feed, Installed: installed, Payload: payload})
}

// consumeSigningBootstrap clears the one-time ad-hoc enrollment before any
// bundle swap or elevation prompt. Disabled signing and already-installed
// certificate pins have no bootstrap to consume and do no policy I/O here.
func consumeSigningBootstrap(policy *SigningConfig) error {
	if runtime.GOOS != "darwin" || policy == nil || policy.Bootstrap == nil {
		return nil
	}
	consumed := *policy
	consumed.Bootstrap = nil
	if err := writeSigningJSON(signingPath(), &consumed); err != nil {
		return fmt.Errorf("local update signing: bootstrap enrollment could not be consumed before install: %v", err)
	}
	return nil
}

// restoreSigningBootstrap restores a pre-consumed bootstrap enrollment after a
// failed swap only when the installed bundle is verified to still match that
// bootstrap snapshot and the saved policy still matches the consumed state.
func restoreSigningBootstrap(policy *SigningConfig, bundle string) error {
	if runtime.GOOS != "darwin" || policy == nil || policy.Bootstrap == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	installed, err := inspectSigningApp(ctx, bundle)
	if err != nil {
		return fmt.Errorf("bootstrap enrollment kept consumed because installed app could not be verified: %v", err)
	}
	if !reflect.DeepEqual(installed, *policy.Bootstrap) {
		return errors.New("bootstrap enrollment kept consumed because installed app changed")
	}
	consumed := *policy
	consumed.Bootstrap = nil
	current, err := Signing()
	if err != nil {
		return fmt.Errorf("bootstrap enrollment could not be restored: %v", err)
	}
	if current == nil || policyDigest(current) != policyDigest(&consumed) {
		return errors.New("signing policy changed before bootstrap enrollment could be restored")
	}
	if err := writeSigningJSON(signingPath(), policy); err != nil {
		return fmt.Errorf("bootstrap enrollment could not be restored: %v", err)
	}
	return nil
}

// Called with signingLock held, before either installation entry point mutates
// any bundle. It verifies only: private keys are never used during installation.
func signingPreflight(staged, bundle string) (*SigningConfig, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil
	}
	c, err := Signing()
	if err != nil {
		return nil, err
	}
	var r signingReceipt
	err = readSigningJSON(receiptPath(staged), &r)
	if c == nil && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || c == nil || r.Version != signingReceiptVersion || r.Policy != policyDigest(c) || r.Feed != c.Feed || Feed() != c.Feed {
		return nil, ErrSigningStale
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	installed, payload, err := verifyLocalPair(ctx, c, bundle, staged)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSigningStale, err)
	}
	if !reflect.DeepEqual(installed, r.Installed) || !reflect.DeepEqual(payload, r.Payload) {
		return nil, ErrSigningStale
	}
	return c, nil
}
