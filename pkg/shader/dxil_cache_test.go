package shader

import (
	"bytes"
	"testing"
)

func TestDXILCacheEncodeDecodeRoundTrip(t *testing.T) {
	orig := &EmittedDXIL{
		Stage:              StagePS,
		Bytecode:           []byte("DXBC_TEST_PAYLOAD_1234567890"),
		TotalInsts:         420,
		LoweredInsts:       395,
		CBDescriptorSlot:   2,
		SRVDescriptorSlots: []uint32{0, 3, 7},
		InputElements: []SigElement{
			{Stream: 0, SemanticName: "POSITION", SemanticIndex: 0, SystemValue: 1, ComponentType: 3, Register: 0, Mask: 0x0F, ReadWriteMask: 0x0F},
			{Stream: 0, SemanticName: "TEXCOORD", SemanticIndex: 1, SystemValue: 0, ComponentType: 3, Register: 1, Mask: 0x03, ReadWriteMask: 0x03},
		},
	}
	enc := encodeDXILCacheEntry(orig)
	got, ok := decodeDXILCacheEntry(enc)
	if !ok {
		t.Fatal("decodeDXILCacheEntry a échoué")
	}
	if got.Stage != orig.Stage || !bytes.Equal(got.Bytecode, orig.Bytecode) || got.TotalInsts != orig.TotalInsts ||
		got.LoweredInsts != orig.LoweredInsts || got.CBDescriptorSlot != orig.CBDescriptorSlot ||
		len(got.SRVDescriptorSlots) != 3 || len(got.InputElements) != 2 ||
		got.InputElements[0].SystemValue != 1 ||
		got.InputElements[1].SemanticName != "TEXCOORD" || got.InputElements[1].SemanticIndex != 1 {
		t.Fatalf("mismatch après round-trip: got=%+v want=%+v", got, orig)
	}
}
