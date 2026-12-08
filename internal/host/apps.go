//go:build windows

package host

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"palmdesk/internal/win"
)

// AppItem is an app the phone can launch. Icon is the hash of its icon once
// rendered; the phone keeps icons by hash and asks only for those it lacks.
type AppItem struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Group string `json:"group"`
	Icon  string `json:"ih,omitempty"`
}

type iconEntry struct {
	hash string
	png  []byte
}

// catalog keeps the PC's app list and rendered icons, so the phone's app
// panel opens at once. Reading the Start menu takes a second or two and
// rendering hundreds of icons takes longer, so both happen in the
// background and icons are kept on disk across restarts.
type catalog struct {
	dir string
	log *log.Logger

	mu      sync.Mutex
	apps    []win.App
	at      time.Time
	loading chan struct{}
	icons   map[string]iconEntry
	failed  map[string]time.Time
}

func newCatalog(dir string, lg *log.Logger) *catalog {
	_ = os.MkdirAll(dir, 0o700)
	return &catalog{dir: dir, log: lg, icons: map[string]iconEntry{}, failed: map[string]time.Time{}}
}

// List returns the app list. The first call waits for it; later calls get
// the cached list at once and refresh it in the background when older than
// maxAge.
func (c *catalog) List(maxAge time.Duration) []AppItem {
	c.mu.Lock()
	apps, at := c.apps, c.at
	c.mu.Unlock()
	if apps == nil {
		c.refresh()
		c.mu.Lock()
		apps = c.apps
		c.mu.Unlock()
	} else if time.Since(at) > maxAge {
		go c.refresh()
	}
	out := make([]AppItem, 0, len(apps))
	for _, a := range apps {
		out = append(out, AppItem{Name: a.Name, Path: a.Path, Group: a.Group, Icon: c.knownHash(a.Path)})
	}
	return out
}

func (c *catalog) refresh() {
	c.mu.Lock()
	if ch := c.loading; ch != nil {
		c.mu.Unlock()
		<-ch
		return
	}
	ch := make(chan struct{})
	c.loading = ch
	c.mu.Unlock()
	t0 := time.Now()
	apps := win.Apps()
	c.mu.Lock()
	c.apps, c.at, c.loading = apps, time.Now(), nil
	c.mu.Unlock()
	close(ch)
	c.log.Printf("apps: %d listed in %v", len(apps), time.Since(t0).Round(time.Millisecond))
	go c.warm(apps)
}

// warm renders every icon that is not on disk yet.
func (c *catalog) warm(apps []win.App) {
	t0 := time.Now()
	n, bad := 0, 0
	for _, a := range apps {
		if c.knownHash(a.Path) != "" {
			continue
		}
		if _, _, err := c.Icon(a.Path); err != nil {
			bad++
		} else {
			n++
		}
	}
	if n+bad > 0 {
		c.log.Printf("icons: %d rendered, %d without icon, in %v", n, bad, time.Since(t0).Round(time.Millisecond))
	}
}

// file names an icon's cache file after the item and, for files, their size
// and time, so a changed shortcut gets a new icon.
func (c *catalog) file(key string) string {
	stamp := ""
	if len(key) > 2 && key[1] == ':' {
		if fi, err := os.Stat(key); err == nil {
			stamp = fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())
		}
	}
	h := sha1.Sum([]byte(strings.ToLower(key) + "|" + stamp))
	return filepath.Join(c.dir, hex.EncodeToString(h[:10])+".png")
}

func hashOf(png []byte) string {
	h := sha1.Sum(png)
	return hex.EncodeToString(h[:6])
}

// knownHash returns the icon hash if the icon is rendered already.
func (c *catalog) knownHash(key string) string {
	if key == "" {
		return ""
	}
	c.mu.Lock()
	e, ok := c.icons[key]
	c.mu.Unlock()
	if ok {
		return e.hash
	}
	b, err := os.ReadFile(c.file(key))
	if err != nil {
		return ""
	}
	e = iconEntry{hashOf(b), b}
	c.mu.Lock()
	c.icons[key] = e
	c.mu.Unlock()
	return e.hash
}

// Icon returns an item's icon as PNG and its hash, rendering it if needed.
func (c *catalog) Icon(key string) (string, []byte, error) {
	if key == "" {
		return "", nil, fmt.Errorf("no key")
	}
	if h := c.knownHash(key); h != "" {
		c.mu.Lock()
		e := c.icons[key]
		c.mu.Unlock()
		return h, e.png, nil
	}
	c.mu.Lock()
	t, failed := c.failed[key]
	c.mu.Unlock()
	if failed && time.Since(t) < 10*time.Minute {
		return "", nil, fmt.Errorf("no icon")
	}
	b, err := win.IconPNG(key, 96)
	if err != nil {
		c.mu.Lock()
		c.failed[key] = time.Now()
		c.mu.Unlock()
		return "", nil, err
	}
	_ = os.WriteFile(c.file(key), b, 0o600)
	e := iconEntry{hashOf(b), b}
	c.mu.Lock()
	c.icons[key] = e
	c.mu.Unlock()
	return e.hash, b, nil
}
