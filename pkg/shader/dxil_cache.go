package shader

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

const dxilCacheVersion = "dxil-v30"

var (
	dxilCacheDirOnce sync.Once
	dxilCacheDirPath string
	dxilCacheHits    atomic.Uint64
)

func dxilCacheDir() string {
	dxilCacheDirOnce.Do(func() {
		base, err := os.UserCacheDir()
		if err != nil || base == "" {
			base = os.TempDir()
		}
		dir := filepath.Join(base, "gta-vi-astral", "dxil-cache-v14")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			dxilCacheDirPath = dir
		}
	})
	return dxilCacheDirPath
}

// DXILCacheHits retourne le nombre total de shaders DXIL servis directement depuis le cache disque.
func DXILCacheHits() uint64 { return dxilCacheHits.Load() }

// EmitDXILCached exécute EmitDXIL avec mise en cache disque binaire rapide
// (clé = SHA-256 des octets DXBC bruts + stage + version compilateur).
func EmitDXILCached(rawDXBC []byte, c *Container, prog NativeProgram) (*EmittedDXIL, error) {
	dir := dxilCacheDir()
	var cachePath string
	if dir != "" && len(rawDXBC) >= 32 {
		h := sha256.New()
		h.Write([]byte(dxilCacheVersion))
		h.Write([]byte{0, byte(prog.Stage)})
		h.Write(rawDXBC)
		key := hex.EncodeToString(h.Sum(nil)[:16])
		cachePath = filepath.Join(dir, key+".dxilc")
		if raw, err := os.ReadFile(cachePath); err == nil {
			if out, ok := decodeDXILCacheEntry(raw); ok {
				dxilCacheHits.Add(1)
				return out, nil
			}
		}
	}
	out, err := EmitDXIL(c, prog)
	if err != nil || out == nil || len(out.Bytecode) == 0 {
		return out, err
	}
	if cachePath != "" {
		if enc := encodeDXILCacheEntry(out); len(enc) > 0 {
			tmp := cachePath + ".tmp"
			if os.WriteFile(tmp, enc, 0o644) == nil {
				_ = os.Rename(tmp, cachePath)
			}
		}
	}
	return out, nil
}

// Format binaire compact :
// [0..4]   magic "ADX2"
// [4..8]   Stage (u32)
// [8..12]  TotalInsts (u32)
// [12..16] LoweredInsts (u32)
// [16..20] CBDescriptorSlot (u32)
// [20..24] numSRVSlots (u32)
// [24..28] numInputElems (u32)
// [28..32] bytecodeLen (u32)
// suivi de srvSlots (u32*n), inputElems, puis bytecode.
func encodeDXILCacheEntry(out *EmittedDXIL) []byte {
	if out == nil || len(out.Bytecode) == 0 {
		return nil
	}
	size := 32 + len(out.SRVDescriptorSlots)*4 + len(out.Bytecode)
	for _, el := range out.InputElements {
		size += 3 + len(el.SemanticName) + 20
	}
	buf := make([]byte, 0, size)
	buf = append(buf, 'A', 'D', 'X', '2')
	var u32 [4]byte
	putU32 := func(v uint32) {
		binary.LittleEndian.PutUint32(u32[:], v)
		buf = append(buf, u32[:]...)
	}
	putU32(uint32(out.Stage))
	putU32(uint32(out.TotalInsts))
	putU32(uint32(out.LoweredInsts))
	putU32(out.CBDescriptorSlot)
	putU32(uint32(len(out.SRVDescriptorSlots)))
	putU32(uint32(len(out.InputElements)))
	putU32(uint32(len(out.Bytecode)))
	for _, s := range out.SRVDescriptorSlots {
		putU32(s)
	}
	for _, el := range out.InputElements {
		name := el.SemanticName
		if len(name) > 255 {
			name = name[:255]
		}
		buf = append(buf, byte(len(name)), el.Mask, el.ReadWriteMask)
		buf = append(buf, name...)
		putU32(el.Stream)
		putU32(el.SemanticIndex)
		putU32(el.SystemValue)
		putU32(el.ComponentType)
		putU32(el.Register)
	}
	buf = append(buf, out.Bytecode...)
	return buf
}

func decodeDXILCacheEntry(b []byte) (*EmittedDXIL, bool) {
	if len(b) < 32 || b[0] != 'A' || b[1] != 'D' || b[2] != 'X' || b[3] != '2' {
		return nil, false
	}
	stage := HwStage(binary.LittleEndian.Uint32(b[4:8]))
	totalInsts := int(binary.LittleEndian.Uint32(b[8:12]))
	loweredInsts := int(binary.LittleEndian.Uint32(b[12:16]))
	cbSlot := binary.LittleEndian.Uint32(b[16:20])
	numSRVs := int(binary.LittleEndian.Uint32(b[20:24]))
	numElems := int(binary.LittleEndian.Uint32(b[24:28]))
	bcLen := int(binary.LittleEndian.Uint32(b[28:32]))
	if numSRVs < 0 || numSRVs > 64 || numElems < 0 || numElems > 64 || bcLen <= 0 || bcLen > (16<<20) {
		return nil, false
	}
	off := 32
	if off+numSRVs*4 > len(b) {
		return nil, false
	}
	srvs := make([]uint32, numSRVs)
	for i := 0; i < numSRVs; i++ {
		srvs[i] = binary.LittleEndian.Uint32(b[off : off+4])
		off += 4
	}
	elems := make([]SigElement, numElems)
	for i := 0; i < numElems; i++ {
		if off+3 > len(b) {
			return nil, false
		}
		nLen := int(b[off])
		mask := b[off+1]
		rwMask := b[off+2]
		off += 3
		if off+nLen+20 > len(b) {
			return nil, false
		}
		name := string(b[off : off+nLen])
		off += nLen
		stream := binary.LittleEndian.Uint32(b[off : off+4])
		semIdx := binary.LittleEndian.Uint32(b[off+4 : off+8])
		sysVal := binary.LittleEndian.Uint32(b[off+8 : off+12])
		comp := binary.LittleEndian.Uint32(b[off+12 : off+16])
		reg := binary.LittleEndian.Uint32(b[off+16 : off+20])
		off += 20
		elems[i] = SigElement{
			Stream:        stream,
			SemanticName:  name,
			SemanticIndex: semIdx,
			SystemValue:   sysVal,
			ComponentType: comp,
			Register:      reg,
			Mask:          mask,
			ReadWriteMask: rwMask,
		}
	}
	if off+bcLen != len(b) {
		return nil, false
	}
	bc := make([]byte, bcLen)
	copy(bc, b[off:off+bcLen])
	return &EmittedDXIL{
		Stage:              stage,
		Bytecode:           bc,
		TotalInsts:         totalInsts,
		LoweredInsts:       loweredInsts,
		CBDescriptorSlot:   cbSlot,
		SRVDescriptorSlots: srvs,
		InputElements:      elems,
	}, true
}
