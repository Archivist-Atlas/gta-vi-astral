//go:build windows

package gpu

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

const shaderCacheVersion = "v1"

type dxbcDiskCache struct {
	mu      sync.RWMutex
	dir     string
	mem     map[string][]byte
	hits    atomic.Uint64
	misses  atomic.Uint64
	initErr bool
}

var globalShaderCache = &dxbcDiskCache{
	mem: make(map[string][]byte),
}

func (c *dxbcDiskCache) ensureDirLocked() string {
	if c.dir != "" || c.initErr {
		return c.dir
	}
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "gta-vi-astral", "shader-cache")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.initErr = true
		return ""
	}
	c.dir = dir
	return dir
}

func shaderCacheKey(source, entryPoint, target string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(shaderCacheVersion))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(target))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(entryPoint))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(source))
	return hex.EncodeToString(h.Sum(nil))
}

func (c *dxbcDiskCache) Get(key string) ([]byte, bool) {
	c.mu.RLock()
	if b, ok := c.mem[key]; ok {
		c.mu.RUnlock()
		c.hits.Add(1)
		return b, true
	}
	dir := c.dir
	c.mu.RUnlock()

	if dir == "" {
		c.mu.Lock()
		dir = c.ensureDirLocked()
		c.mu.Unlock()
	}
	if dir == "" {
		return nil, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, key+".dxbc"))
	if err != nil || len(raw) < 32 {
		c.misses.Add(1)
		return nil, false
	}
	c.mu.Lock()
	c.mem[key] = raw
	c.mu.Unlock()
	if n := c.hits.Add(1); n == 1 || n%25 == 0 {
		slog.Info("Cache shaders DXBC disque actif", "hits", n, "dir", dir)
	}
	return raw, true
}

func (c *dxbcDiskCache) Put(key string, bc []byte) {
	if len(bc) < 32 {
		return
	}
	cp := make([]byte, len(bc))
	copy(cp, bc)
	c.mu.Lock()
	c.mem[key] = cp
	dir := c.ensureDirLocked()
	c.mu.Unlock()
	if dir == "" {
		return
	}
	dst := filepath.Join(dir, key+".dxbc")
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, cp, 0o644); err == nil {
		if err := os.Rename(tmp, dst); err != nil {
			_ = os.Remove(dst)
			_ = os.Rename(tmp, dst)
		}
	}
}
