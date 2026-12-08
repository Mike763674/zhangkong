//go:build windows

package host

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"palmdesk/internal/proto"
	"palmdesk/internal/win"
)

// DataDir holds the host's identity, settings and paired phones.
const DataDir = `C:\ProgramData\palmdesk`

// The server a new installation registers with, and the pin of its
// certificate (what `palmdesk-server -print-pin` says). The source names
// none: either config.json's "server" and "pin" are filled in after the
// first start, or a build for one's own server sets them with
//
//	-ldflags "-X palmdesk/internal/host.DefaultServer=wss://HOST:3478/ws -X palmdesk/internal/host.DefaultPin=PIN"
var (
	DefaultServer = ""
	DefaultPin    = ""
)

type Config struct {
	Server    string `json:"server"`
	Pin       string `json:"pin"`
	Name      string `json:"name"`
	GPU       string `json:"gpu"`
	FFmpeg    string `json:"ffmpeg"`
	Encoder   string `json:"encoder"`
	Bitrate   int    `json:"bitrate"`
	Interface string `json:"interface"`

	// Capture is "" (Desktop Duplication, falling back by itself) or "wgc"
	// (always Windows Graphics Capture), see capture.go.
	Capture string `json:"capture"`

	// Smooth is false for a picture shown the moment it arrives (the phone
	// is asked not to buffer frames to even out the network), true to leave
	// the phone's own smoothing on, at the cost of some delay.
	Smooth bool `json:"smooth"`

	// NoNudge turns off the nudges that bring the screen's latest picture
	// out (nudger.go): the phone is then a picture behind until the screen
	// changes again.
	NoNudge bool `json:"noNudge"`

	// LaunchElevated has programs the phone opens run as administrator, as
	// the host does (win.LaunchElevated). Off, they run as the signed-in
	// user would start them; one that asks to be raised after it starts
	// then puts up a UAC prompt on the secure desktop, which the phone
	// cannot see or answer: a PC nobody sits at may want this on.
	LaunchElevated bool `json:"launchElevated"`
}

type Phone struct {
	ID    string    `json:"id"`
	Pub   string    `json:"pub"`
	Name  string    `json:"name"`
	Added time.Time `json:"added"`

	// SignedConnect: the phone has shown that it signs its requests for a
	// session (protocol 9 on): a session it asked for signed (through the
	// server, or on the local network saying 9) connected. From then on a
	// request through the server without its signature is refused, so that
	// a server cannot go back to unsigned ones in its name (see
	// connauth.go). Pairing the phone again starts it afresh.
	SignedConnect bool `json:"signedConnect,omitempty"`
}

type Store struct {
	dir    string
	mu     sync.Mutex
	Cfg    Config
	Key    *ecdsa.PrivateKey
	phones []Phone

	// phonesBad is why phones.json could not be taken (set by Load only):
	// no phone is trusted then, and the list is not saved over it.
	phonesBad error
}

func defaults() Config {
	name, _ := os.Hostname()
	c := Config{Server: DefaultServer, Pin: DefaultPin, Name: name, GPU: "default", Encoder: "h264_mf", Bitrate: 8_000_000}
	for _, d := range win.Displays() {
		a := strings.ToLower(d.Adapter)
		switch {
		case strings.Contains(a, "nvidia"):
			c.GPU, c.Encoder = d.Adapter, "h264_nvenc"
		case strings.Contains(a, "radeon") && c.Encoder != "h264_nvenc":
			c.GPU, c.Encoder = d.Adapter, "h264_amf"
		case strings.Contains(a, "intel") && c.Encoder == "h264_mf":
			c.GPU, c.Encoder = d.Adapter, "h264_qsv"
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		c.FFmpeg = p
	} else {
		// Where winget puts it (the host may start before PATH has it).
		c.FFmpeg = filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Links", "ffmpeg.exe")
	}
	return c
}

// PrepareDir makes dir the host's data folder: for SYSTEM and administrators
// only, and refused when someone else made it or has something in it (see
// win.SecureDir).
func PrepareDir(dir string) error {
	return win.SecureDir(dir)
}

// Open makes dir ready (PrepareDir) and loads the host's state from it
// (Load).
func Open(dir string, logf func(string, ...any)) (*Store, error) {
	if err := PrepareDir(dir); err != nil {
		return nil, err
	}
	return Load(dir, logf)
}

// Load loads (or creates) the host's state in dir, a folder PrepareDir has
// made ready. What it finds damaged and sets aside, it tells logf (which may
// be nil).
func Load(dir string, logf func(string, ...any)) (*Store, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	key, err := proto.LoadOrCreateKey(filepath.Join(dir, "host.key"))
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, Key: key, Cfg: defaults()}
	if err := loadConfig(dir, &s.Cfg, logf); err != nil {
		return nil, err
	}
	if err := s.loadPhones(logf); err != nil {
		return nil, err
	}
	return s, nil
}

// utf8BOM is what Notepad or PowerShell may put in front of a file edited by
// hand.
var utf8BOM = []byte("\xef\xbb\xbf")

// parseConfig reads config.json's b over c (a copy, so c stays as it was
// when b is no good).
func parseConfig(b []byte, c Config) (Config, error) {
	err := json.Unmarshal(bytes.TrimPrefix(b, utf8BOM), &c)
	return c, err
}

// loadConfig reads config.json over the defaults in c. A good one is kept
// as config.json.bak as well (written when that is not it already), and is
// itself written only when what it says changes (e.g. a new setting gets
// its default), after that copy. A damaged one (a power cut can leave a
// file of zeros, a hand edit a typing error) is kept as config.json.bad,
// and config.json.bak takes its place; without a good one that is an
// error, as the defaults would lose the server and its pin.
func loadConfig(dir string, c *Config, logf func(string, ...any)) error {
	path := filepath.Join(dir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		// Not the defaults: they would then be written over it.
		return fmt.Errorf("config.json: %w", err)
	}
	exists, good := err == nil, false
	if exists {
		cfg, perr := parseConfig(b, *c)
		if perr == nil {
			good = true
		} else {
			bak, berr := os.ReadFile(path + ".bak")
			if berr == nil {
				cfg, berr = parseConfig(bak, *c)
			}
			if berr != nil {
				return fmt.Errorf("config.json: %v; there is no good config.json.bak to go back to: put it right, or delete it to start again from the defaults (without the server and its pin)", perr)
			}
			if err := writeFileWhole(path+".bad", b); err != nil {
				*c = cfg
				logf("config.json is damaged (%v): using config.json.bak, and leaving config.json as it is, as keeping a copy of it as config.json.bad failed: %v", perr, err)
				return nil
			}
			logf("config.json was damaged (%v): went back to config.json.bak; the damaged one is now config.json.bad", perr)
		}
		*c = cfg
	}
	nb, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if good {
		if old, err := os.ReadFile(path + ".bak"); err != nil || !bytes.Equal(old, b) {
			if err := writeFileWhole(path+".bak", b); err != nil {
				// (config.json is not changed without that copy.)
				logf("config.json.bak: %v", err)
				return nil
			}
		}
		if bytes.Equal(nb, b) {
			return nil
		}
	}
	if err := writeFileWhole(path, nb); err != nil {
		logf("config.json: %v", err)
	}
	return nil
}

// loadPhones reads phones.json. A damaged one is not taken for no phones
// (pairing one would then write over the others): it is left as it is,
// with a copy as phones.json.bad, no phone is trusted, and every change to
// the list is refused until someone has put it right or deleted it and
// started the host again.
func (s *Store) loadPhones(logf func(string, ...any)) error {
	path := filepath.Join(s.dir, "phones.json")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("phones.json: %w", err)
	}
	var list []Phone
	if err := json.Unmarshal(bytes.TrimPrefix(b, utf8BOM), &list); err != nil {
		s.phonesBad = fmt.Errorf("phones.json is damaged (%v): put it right, or delete it to pair again, then start the host again", err)
		if old, rerr := os.ReadFile(path + ".bad"); rerr != nil || !bytes.Equal(old, b) {
			if werr := writeFileWhole(path+".bad", b); werr != nil {
				logf("phones.json.bad: %v", werr)
			}
		}
		logf("%v. Until then no phone is trusted, none is paired or unpaired, and no pairing code opens by itself (a copy of it is in phones.json.bad)", s.phonesBad)
		return nil
	}
	s.phones = list
	return nil
}

// PhonesDamaged says why no phone is trusted when phones.json was damaged
// (see loadPhones), and is nil when it was not.
func (s *Store) PhonesDamaged() error {
	return s.phonesBad
}

// writeFileWhole replaces a file in one step: the new content goes to a file
// of its own, is flushed to the disk, and that file is renamed over the old
// one. A crash or power cut leaves the old file or the new one, never half
// of the new one (half a phones.json would unpair every phone), nor one of
// zeros (the rename can reach the disk before the data, which is why the
// flush comes first).
func writeFileWhole(path string, b []byte) error {
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameInUse(tmp, path, renameTries, renamePause)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// A rename that finds either file in use is tried again, renameTries times
// in all, renamePause apart (as internal/win's writeFileWhole does): a virus
// scanner or the search indexer may be reading the file just written, or
// an editor have the old one open, without letting it be replaced
// meanwhile. (Written in place, as before, it mostly could be: a pairing
// whose phone could not be saved now would fail at its last step.)
const (
	renameTries = 10
	renamePause = 50 * time.Millisecond
)

// renameInUse renames from to to, trying again while either is in use.
func renameInUse(from, to string, tries int, pause time.Duration) error {
	var err error
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(pause)
		}
		if err = os.Rename(from, to); err == nil || !fileInUse(err) {
			return err
		}
	}
	return err
}

// fileInUse reports whether a file operation failed because someone else
// has the file open (or it cannot be had for that at all: a folder in the
// way says the same).
func fileInUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// savePhones writes list as phones.json. The callers make list a new slice
// and take it as s.phones only when it was saved, so the list in memory is
// never one the disk does not have: an unpairing that could not be saved
// would otherwise hold only until the host starts again, and asking again
// would find nothing left to unpair.
func (s *Store) savePhones(list []Phone) error {
	if s.phonesBad != nil {
		return s.phonesBad
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeFileWhole(filepath.Join(s.dir, "phones.json"), b)
}

func (s *Store) Phones() []Phone {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Phone(nil), s.phones...)
}

// Trust adds (or replaces) a paired phone.
func (s *Store) Trust(p Phone) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make([]Phone, 0, len(s.phones)+1)
	for _, q := range s.phones {
		if q.ID != p.ID {
			next = append(next, q)
		}
	}
	next = append(next, p)
	if err := s.savePhones(next); err != nil {
		return err
	}
	s.phones = next
	return nil
}

// Forget removes paired phones whose ID starts with prefix (at least 6
// characters) and returns the removed ones.
func (s *Store) Forget(prefix string) ([]Phone, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(prefix) < 6 {
		return nil, errors.New("give at least 6 characters of the phone ID")
	}
	if s.phonesBad != nil {
		return nil, s.phonesBad // the phone may well be in the damaged file
	}
	var next, gone []Phone
	for _, q := range s.phones {
		if strings.HasPrefix(q.ID, prefix) {
			gone = append(gone, q)
		} else {
			next = append(next, q)
		}
	}
	if len(gone) == 0 {
		return nil, nil
	}
	if err := s.savePhones(next); err != nil {
		return nil, err
	}
	s.phones = next
	return gone, nil
}

// TokenPath is where the running host writes the control API token.
func TokenPath() string { return filepath.Join(DataDir, "control.token") }

// NewControlToken creates a fresh random token for the control API and
// stores it where only administrators can read it.
func NewControlToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	t := hex.EncodeToString(b)
	return t, os.WriteFile(TokenPath(), []byte(t), 0o600)
}

// ReadControlToken returns the running host's control token.
func ReadControlToken() (string, error) {
	b, err := os.ReadFile(TokenPath())
	return strings.TrimSpace(string(b)), err
}

// Paired reports whether phone id is paired with this PC.
func (s *Store) Paired(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.phones, func(q Phone) bool { return q.ID == id })
}

// PhoneSigns reports whether paired phone id is known to sign its requests
// (see Phone.SignedConnect).
func (s *Store) PhoneSigns(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.phones {
		if q.ID == id {
			return q.SignedConnect
		}
	}
	return false
}

// MarkSigns records that paired phone id signs its requests (see
// Phone.SignedConnect). It reports whether that is new, and saved: a phone
// that is not paired, or marked already, is left as it is. As with every
// change to the list, the list in memory changes only once it is saved (see
// savePhones); one that could not be saved is tried again the next time.
func (s *Store) MarkSigns(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.phones, func(q Phone) bool { return q.ID == id })
	if i < 0 || s.phones[i].SignedConnect {
		return false, nil
	}
	next := slices.Clone(s.phones)
	next[i].SignedConnect = true
	if err := s.savePhones(next); err != nil {
		return false, err
	}
	s.phones = next
	return true, nil
}

// PhonePub returns the key of a paired phone, checking it matches the ID.
func (s *Store) PhonePub(id, pub string) (*ecdsa.PublicKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.phones {
		if q.ID == id && q.Pub == pub && proto.IDOf(pub) == id {
			k, err := proto.ParsePub(pub)
			return k, err == nil
		}
	}
	return nil, false
}
