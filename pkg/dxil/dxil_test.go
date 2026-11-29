package dxil

import (
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func TestMD5CoreMatchesStandard(t *testing.T) {
	// MD5 standard de "abc" via md5Block
	block := make([]byte, 64)
	copy(block, "abc")
	block[3] = 0x80
	binary.LittleEndian.PutUint64(block[56:64], 24)
	state := [4]uint32{0x67452301, 0xEFCDAB89, 0x98BADCFE, 0x10325476}
	md5Block(&state, block)
	var raw [16]byte
	for i, s := range state {
		binary.LittleEndian.PutUint32(raw[4*i:4*i+4], s)
	}
	got := hex.EncodeToString(raw[:])
	want := "900150983cd24fb0d6963f7d28e17f72"
	if got != want {
		t.Fatalf("md5Block(\"abc\") = %s, attendu %s", got, want)
	}
}

func TestBuildDXILVSPSAndBindlessCS(t *testing.T) {
	// 1. Vertex Shader SM 6.6 minimal : SV_Position constant
	vs := NewShader(StageVS)
	vs.Outputs = []SigElement{
		{Name: "SV_Position", Index: 0, Kind: 3, Comp: 9, Interp: 4, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
	}
	zero := vs.M.F32(0)
	one := vs.M.F32(1)
	row0 := vs.M.I32(0)
	vs.StoreOutputF32(vs.Entry, 0, row0, 0, zero)
	vs.StoreOutputF32(vs.Entry, 0, row0, 1, zero)
	vs.StoreOutputF32(vs.Entry, 0, row0, 2, zero)
	vs.StoreOutputF32(vs.Entry, 0, row0, 3, one)
	vs.M.Terminate(vs.Entry, Term{Kind: TermRet})
	vsBytes := vs.Finish()
	if len(vsBytes) < 128 || string(vsBytes[:4]) != "DXBC" {
		t.Fatalf("conteneur VS DXIL invalide (len=%d)", len(vsBytes))
	}

	// 2. Pixel Shader SM 6.6 minimal : SV_Target0 = (1, 0, 1, 1)
	ps := NewShader(StagePS)
	ps.Outputs = []SigElement{
		{Name: "SV_Target", Index: 0, Kind: 16, Comp: 9, Interp: 0, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
	}
	psZero := ps.M.F32(0)
	psOne := ps.M.F32(1)
	psRow0 := ps.M.I32(0)
	ps.StoreOutputF32(ps.Entry, 0, psRow0, 0, psOne)
	ps.StoreOutputF32(ps.Entry, 0, psRow0, 1, psZero)
	ps.StoreOutputF32(ps.Entry, 0, psRow0, 2, psOne)
	ps.StoreOutputF32(ps.Entry, 0, psRow0, 3, psOne)
	ps.M.Terminate(ps.Entry, Term{Kind: TermRet})
	psBytes := ps.Finish()
	if len(psBytes) < 128 || string(psBytes[:4]) != "DXBC" {
		t.Fatalf("conteneur PS DXIL invalide (len=%d)", len(psBytes))
	}

	// 3. Compute Shader SM 6.6 Bindless : écrit dans ResourceDescriptorHeap[0] (RWByteAddressBuffer)
	cs := NewShader(StageCS)
	cs.Threads = [3]uint32{64, 1, 1}
	tid := cs.ThreadID(cs.Entry, 0)
	h := cs.CreateHandleFromHeap(cs.Entry, cs.M.I32(0), false, false, 11|0x1000, 0)
	off := cs.M.Bin(cs.Entry, BinShl, tid, cs.M.I32(2))
	cs.RawBufferStoreI32(cs.Entry, h, off, tid, cs.M.Undef(cs.T.I32), cs.M.Undef(cs.T.I32), cs.M.Undef(cs.T.I32), 1)
	cs.M.Terminate(cs.Entry, Term{Kind: TermRet})
	csBytes := cs.Finish()
	if len(csBytes) < 128 || string(csBytes[:4]) != "DXBC" {
		t.Fatalf("conteneur CS Bindless DXIL invalide (len=%d)", len(csBytes))
	}
}
