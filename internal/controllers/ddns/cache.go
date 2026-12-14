package ddns

import (
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/safefs"
)

const (
	cacheFile   = "cache.jsonc"
	cacheHeader = "hearthctl ddns zone cache: Cloudflare zone name -> zone ID.\n" +
		"Written by the hearthctl daemon, which rewrites this file; safe to delete (it is rebuilt)."
)

// zoneCache maps zone name -> Cloudflare zone ID, persisted to
// <StateDir>/cache.jsonc (JSONC). Loaded lazily (factories must not do I/O).
// An empty dir keeps the cache in memory only.
type zoneCache struct {
	dir    string
	mu     sync.Mutex
	loaded bool
	zones  map[string]string
}

type cacheDoc struct {
	Zones map[string]string `json:"zones"`
}

func newZoneCache(dir string) *zoneCache { return &zoneCache{dir: dir, zones: map[string]string{}} }

func (c *zoneCache) loadLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.dir == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(c.dir, cacheFile))
	if err != nil {
		return
	}
	var d cacheDoc
	if jsonc.Unmarshal(b, &d) == nil {
		for k, v := range d.Zones {
			if k != "" && v != "" {
				c.zones[k] = v
			}
		}
	}
}

func (c *zoneCache) get(zone string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	id, ok := c.zones[zone]
	return id, ok
}

func (c *zoneCache) set(zone, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	if c.zones[zone] == id {
		return nil
	}
	c.zones[zone] = id
	return c.saveLocked()
}

func (c *zoneCache) invalidate(zone string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	if _, ok := c.zones[zone]; !ok {
		return nil
	}
	delete(c.zones, zone)
	return c.saveLocked()
}

func (c *zoneCache) snapshot() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	return maps.Clone(c.zones)
}

// saveLocked writes atomically (safefs: temp file, fsync, rename, dir fsync).
func (c *zoneCache) saveLocked() error {
	if c.dir == "" {
		return nil
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	d, err := safefs.OpenDir(c.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteJSONC(cacheFile, cacheDoc{Zones: c.zones}, cacheHeader, 0o600)
}
