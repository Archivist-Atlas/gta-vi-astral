//go:build windows

package gpu

import (
	"bytes"
	"testing"
)

func TestDXBCDiskCacheRoundTrip(t *testing.T) {
	c := &dxbcDiskCache{
		dir: t.TempDir(),
		mem: make(map[string][]byte),
	}
	key := shaderCacheKey("float4 PSMain() : SV_Target { return 1; }", "PSMain", "ps_5_0")
	if _, ok := c.Get(key); ok {
		t.Fatalf("expected cache miss before Put")
	}
	payload := bytes.Repeat([]byte("DXBC"), 16)
	c.Put(key, payload)

	// Re-open with empty in-memory map to force disk read
	c2 := &dxbcDiskCache{
		dir: c.dir,
		mem: make(map[string][]byte),
	}
	got, ok := c2.Get(key)
	if !ok || !bytes.Equal(got, payload) {
		t.Fatalf("expected disk cache hit matching payload, ok=%v len=%d", ok, len(got))
	}
}
