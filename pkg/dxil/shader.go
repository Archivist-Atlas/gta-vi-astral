package dxil

import (
	"encoding/binary"
	"sort"
)

// Stage identifie l'étage d'un shader DXIL SM 6.6.
type Stage uint8

const (
	StagePS Stage = 0
	StageVS Stage = 1
	StageGS Stage = 2
	StageCS Stage = 5
	StageMS Stage = 13
)

// Drapeaux DXIL (métadonnées ShaderFlags + section SFI0).
const (
	FlagRawBuffers     uint64 = 1 << 4
	FlagStencilRef     uint64 = 1 << 11
	FlagTypedUAVLoads  uint64 = 1 << 13
	FlagUAVsEveryStage uint64 = 1 << 16
	FlagROVs           uint64 = 1 << 18
	FlagWaveOps        uint64 = 1 << 19
	FlagInt64          uint64 = 1 << 20
	FlagAtomic64Typed  uint64 = 1 << 27
	FlagResourceHeap   uint64 = 1 << 30
	FlagSamplerHeap    uint64 = 1 << 31
	FlagAtomic64Heap   uint64 = 1 << 32
)

// Spaces de liaison SM 6.6 (alignés sur l'architecture bindless).
const (
	UserDataSpace uint32 = 0
	SamplerSpace  uint32 = 0
	RootCBVSpace  uint32 = 1
	MemorySpace   uint32 = 2
)

// ShaderTypes regroupe les types DXIL standards pré-déclarés dans un Shader.
type ShaderTypes struct {
	Void    Ty
	I1      Ty
	I8      Ty
	I32     Ty
	I64     Ty
	F32     Ty
	Handle  Ty
	Props   Ty
	Bind    Ty
	CBufRet Ty
	ResRetF Ty
	ResRetI Ty
}

type rootResBinding struct {
	slot     uint32
	space    uint32
	isTex2D  bool
	handle   V
}

// Shader construit un shader DXIL SM 6.6 complet (VS, PS, CS, MS ou GS).
type Shader struct {
	M        *Module
	T        ShaderTypes
	Stage    Stage
	Inputs   []SigElement
	Outputs  []SigElement
	Prims    []SigElement
	Mesh     *MeshInfo
	GSMaxVtx uint32
	Threads  [3]uint32
	WaveSize uint32
	Flags    uint64

	UserDataDwords uint32
	RootCBVs       []rootResBinding
	RootSRVs       []rootResBinding
	RootUAVs       []rootResBinding
	Samplers       uint32
	CmpSamplers    uint64

	MainFn V
	Entry  int
}

// NewShader initialise un constructeur de shader DXIL SM 6.6.
func NewShader(stage Stage) *Shader {
	m := NewModule()
	voidT := m.Void()
	i1T := m.Int(1)
	i8T := m.Int(8)
	i32T := m.Int(32)
	i64T := m.Int(64)
	f32T := m.Float()

	i8Ptr := m.Ptr(i8T, 0)
	handleT := m.NamedStruct("dx.types.Handle", []Ty{i8Ptr})
	propsT := m.NamedStruct("dx.types.ResProps", []Ty{i32T, i32T})
	bindT := m.NamedStruct("dx.types.ResBind", []Ty{i32T, i32T, i32T, i8T})
	cbufRetT := m.NamedStruct("dx.types.CBufRet.f32", []Ty{f32T, f32T, f32T, f32T})
	resRetFT := m.NamedStruct("dx.types.ResRet.f32", []Ty{f32T, f32T, f32T, f32T, i32T})
	resRetIT := m.NamedStruct("dx.types.ResRet.i32", []Ty{i32T, i32T, i32T, i32T, i32T})

	mainTy := m.FuncTy(voidT, nil)
	mainFn := m.Function("main", mainTy, AttrNone, true)
	entry := m.NewBlock()

	return &Shader{
		M:      m,
		Stage:  stage,
		MainFn: mainFn,
		Entry:  entry,
		T: ShaderTypes{
			Void:    voidT,
			I1:      i1T,
			I8:      i8T,
			I32:     i32T,
			I64:     i64T,
			F32:     f32T,
			Handle:  handleT,
			Props:   propsT,
			Bind:    bindT,
			CBufRet: cbufRetT,
			ResRetF: resRetFT,
			ResRetI: resRetIT,
		},
	}
}

// Op déclare et appelle une intrinsèque `dx.op.<suffix>` avec l'opcode `opCode`.
func (s *Shader) Op(b int, suffix string, attr Attr, ret Ty, opCode uint32, args ...V) V {
	params := make([]Ty, 1+len(args))
	params[0] = s.T.I32
	for i, a := range args {
		params[1+i] = s.M.ValueType(a)
	}
	fty := s.M.FuncTy(ret, params)
	fn := s.M.Function("dx.op."+suffix, fty, attr, false)
	callArgs := make([]V, 1+len(args))
	callArgs[0] = s.M.I32(opCode)
	copy(callArgs[1:], args)
	return s.M.Call(b, fn, callArgs)
}

// LoadInputF32 lit une composante float32 d'une entrée de signature (dx.op.loadInput.f32, op=4).
func (s *Shader) LoadInputF32(b int, sigID uint32, row V, col uint8) V {
	return s.Op(b, "loadInput.f32", AttrReadNone, s.T.F32, 4,
		s.M.I32(sigID), row, s.M.I8(col), s.M.Undef(s.T.I32))
}

// LoadInputI32 lit une composante int32/uint32 d'une entrée de signature (dx.op.loadInput.i32, op=4),
// indispensable pour SV_VertexID (kind=1), SV_InstanceID (kind=2) et les attributs entiers 3D.
func (s *Shader) LoadInputI32(b int, sigID uint32, row V, col uint8) V {
	return s.Op(b, "loadInput.i32", AttrReadNone, s.T.I32, 4,
		s.M.I32(sigID), row, s.M.I8(col), s.M.Undef(s.T.I32))
}

// StoreOutputF32 écrit une composante float32 d'une sortie de signature (dx.op.storeOutput.f32, op=5).
func (s *Shader) StoreOutputF32(b int, sigID uint32, row V, col uint8, val V) {
	s.Op(b, "storeOutput.f32", AttrNoUnwind, s.T.Void, 5,
		s.M.I32(sigID), row, s.M.I8(col), val)
}

// StoreOutputI32 écrit une composante int32/uint32 d'une sortie de signature (dx.op.storeOutput.i32, op=5).
func (s *Shader) StoreOutputI32(b int, sigID uint32, row V, col uint8, val V) {
	s.Op(b, "storeOutput.i32", AttrNoUnwind, s.T.Void, 5,
		s.M.I32(sigID), row, s.M.I8(col), val)
}

// CreateHandleFromHeap crée un handle bindless SM 6.6 depuis ResourceDescriptorHeap ou SamplerDescriptorHeap (op=218)
// et l'annote immédiatement via dx.op.annotateHandle (op=216).
func (s *Shader) CreateHandleFromHeap(b int, index V, isSampler, nonUniform bool, propsWord0, propsWord1 uint32) V {
	if isSampler {
		s.Flags |= FlagSamplerHeap
	} else {
		s.Flags |= FlagResourceHeap
	}
	if propsWord0&0x1000 != 0 && (s.Stage == StageVS || s.Stage == StageGS || s.Stage == StageMS) {
		s.Flags |= FlagUAVsEveryStage
	}
	raw := s.Op(b, "createHandleFromHeap", AttrReadNone, s.T.Handle, 218,
		index, s.M.Bool(isSampler), s.M.Bool(nonUniform))
	props := s.M.Aggregate(s.T.Props, []V{s.M.I32(propsWord0), s.M.I32(propsWord1)})
	return s.Op(b, "annotateHandle", AttrReadNone, s.T.Handle, 216, raw, props)
}

// CreateHandleFromBinding crée un handle SM 6.6 depuis un binding déclaré (op=217) + annotateHandle (op=216).
// resClass: 0=SRV, 1=UAV, 2=CBV, 3=Sampler.
func (s *Shader) CreateHandleFromBinding(b int, reg, space uint32, resClass uint8, propsWord0, propsWord1 uint32) V {
	bind := s.M.Aggregate(s.T.Bind, []V{
		s.M.I32(reg), s.M.I32(reg), s.M.I32(space), s.M.I8(resClass),
	})
	raw := s.Op(b, "createHandleFromBinding", AttrReadNone, s.T.Handle, 217,
		bind, s.M.I32(reg), s.M.Bool(false))
	props := s.M.Aggregate(s.T.Props, []V{s.M.I32(propsWord0), s.M.I32(propsWord1)})
	return s.Op(b, "annotateHandle", AttrReadNone, s.T.Handle, 216, raw, props)
}

// DeclareRootCBV déclare un CBV racine en (b<slot>, space=<space>) et retourne son handle annoté.
func (s *Shader) DeclareRootCBV(b int, slot, space uint32) V {
	for _, r := range s.RootCBVs {
		if r.slot == slot && r.space == space {
			return r.handle
		}
	}
	h := s.CreateHandleFromBinding(b, slot, space, 2, 13, 65536)
	s.RootCBVs = append(s.RootCBVs, rootResBinding{slot: slot, space: space, handle: h})
	return h
}

// DeclareRootRawSRV déclare un ByteAddressBuffer SRV racine (t<slot>, space=<space>).
func (s *Shader) DeclareRootRawSRV(b int, slot, space uint32) V {
	for _, r := range s.RootSRVs {
		if r.slot == slot && r.space == space && !r.isTex2D {
			return r.handle
		}
	}
	s.Flags |= FlagRawBuffers
	h := s.CreateHandleFromBinding(b, slot, space, 0, 11, 0)
	s.RootSRVs = append(s.RootSRVs, rootResBinding{slot: slot, space: space, handle: h})
	return h
}

// DeclareTexture2DSRV déclare une Texture2D<float4> classique en (t<slot>, space=<space>).
func (s *Shader) DeclareTexture2DSRV(b int, slot, space uint32) V {
	for _, r := range s.RootSRVs {
		if r.slot == slot && r.space == space && r.isTex2D {
			return r.handle
		}
	}
	h := s.CreateHandleFromBinding(b, slot, space, 0, 2, 9) // Texture2D (2), F32 (9)
	s.RootSRVs = append(s.RootSRVs, rootResBinding{slot: slot, space: space, isTex2D: true, handle: h})
	return h
}

// DeclareStaticSampler déclare un SamplerState en (s<slot>, space=0).
func (s *Shader) DeclareStaticSampler(b int, slot uint32) V {
	if slot+1 > s.Samplers {
		s.Samplers = slot + 1
	}
	return s.CreateHandleFromBinding(b, slot, SamplerSpace, 3, 14, 0)
}

// DeclareRootRawUAV déclare un RWByteAddressBuffer UAV racine (u<slot>, space=<space>).
func (s *Shader) DeclareRootRawUAV(b int, slot, space uint32) V {
	for _, r := range s.RootUAVs {
		if r.slot == slot && r.space == space {
			return r.handle
		}
	}
	s.Flags |= FlagRawBuffers
	if s.Stage == StageVS || s.Stage == StageGS || s.Stage == StageMS {
		s.Flags |= FlagUAVsEveryStage
	}
	h := s.CreateHandleFromBinding(b, slot, space, 1, 11|0x1000, 0)
	s.RootUAVs = append(s.RootUAVs, rootResBinding{slot: slot, space: space, handle: h})
	return h
}

// CBufferLoadF32 charge un float4 depuis un CBV à l'index de registre 16 octets `regIdx` (op=59).
func (s *Shader) CBufferLoadF32(b int, handle, regIdx V) [4]V {
	ret := s.Op(b, "cbufferLoadLegacy.f32", AttrReadOnly, s.T.CBufRet, 59, handle, regIdx)
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// RawBufferLoadI32 lit jusqu'à 4 uint32 depuis un ByteAddressBuffer à l'offset `byteOff` (op=139).
func (s *Shader) RawBufferLoadI32(b int, handle, byteOff V, mask uint8) [4]V {
	s.Flags |= FlagRawBuffers
	ret := s.Op(b, "rawBufferLoad.i32", AttrReadOnly, s.T.ResRetI, 139,
		handle, byteOff, s.M.Undef(s.T.I32), s.M.I8(mask), s.M.I32(4))
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// RawBufferStoreI32 écrit jusqu'à 4 uint32 dans un RWByteAddressBuffer à l'offset `byteOff` (op=140).
func (s *Shader) RawBufferStoreI32(b int, handle, byteOff V, v0, v1, v2, v3 V, mask uint8) {
	s.Flags |= FlagRawBuffers
	s.Op(b, "rawBufferStore.i32", AttrNoUnwind, s.T.Void, 140,
		handle, byteOff, s.M.Undef(s.T.I32), v0, v1, v2, v3, s.M.I8(mask), s.M.I32(4))
}

// AtomicBinOpI32 exécute une opération atomique 32-bit (0=Add, 1=And, 2=Or, 3=Xor, 4=IMin, 5=IMax, 6=UMin, 7=UMax, 8=Exchange)
// sur un RWByteAddressBuffer UAV à l'offset octet `byteOff` (op=78). Indispensable pour le GPU-driven culling ExecuteIndirect !
func (s *Shader) AtomicBinOpI32(b int, handle V, atomicOp uint32, byteOff, val V) V {
	s.Flags |= FlagRawBuffers
	u := s.M.Undef(s.T.I32)
	return s.Op(b, "atomicBinOp.i32", AttrNoUnwind, s.T.I32, 78, handle, s.M.I32(atomicOp), byteOff, u, u, val)
}

// AtomicCompareExchangeI32 exécute un InterlockedCompareExchange 32-bit sur un RWByteAddressBuffer UAV (op=79).
func (s *Shader) AtomicCompareExchangeI32(b int, handle, byteOff, cmpVal, newVal V) V {
	s.Flags |= FlagRawBuffers
	u := s.M.Undef(s.T.I32)
	return s.Op(b, "atomicCompareExchange.i32", AttrNoUnwind, s.T.I32, 79, handle, byteOff, u, u, cmpVal, newVal)
}

// UnaryF32 appelle une intrinsèque unaire float32 (ex. 6=FAbs, 7=Saturate, 12=Cos, 13=Sin, 21=Exp, 23=Log, 24=Sqrt, 25=Rsqrt, 26=Round_ne, 27=Round_ni, 28=Round_pi, 29=Round_z).
func (s *Shader) UnaryF32(b int, opCode uint32, x V) V {
	return s.Op(b, "unary.f32", AttrReadNone, s.T.F32, opCode, x)
}

// BinaryF32 appelle une intrinsèque binaire float32 (35=FMax, 36=FMin).
func (s *Shader) BinaryF32(b int, opCode uint32, a, rhs V) V {
	return s.Op(b, "binary.f32", AttrReadNone, s.T.F32, opCode, a, rhs)
}

// FMA calcule a*b + c via dx.op.tertiary.f32 (op=46).
func (s *Shader) FMA(b int, a, rhs, c V) V {
	return s.Op(b, "tertiary.f32", AttrReadNone, s.T.F32, 46, a, rhs, c)
}

// ThreadID lit SV_DispatchThreadID.comp (op=93).
func (s *Shader) ThreadID(b int, comp uint32) V {
	return s.Op(b, "threadId.i32", AttrReadNone, s.T.I32, 93, s.M.I32(comp))
}

// GroupID lit SV_GroupID.comp (op=94).
func (s *Shader) GroupID(b int, comp uint32) V {
	return s.Op(b, "groupId.i32", AttrReadNone, s.T.I32, 94, s.M.I32(comp))
}

// ThreadIDInGroup lit SV_GroupThreadID.comp (op=95).
func (s *Shader) ThreadIDInGroup(b int, comp uint32) V {
	return s.Op(b, "threadIdInGroup.i32", AttrReadNone, s.T.I32, 95, s.M.I32(comp))
}

// Barrier insère une barrière mémoire / groupe (op=80).
func (s *Shader) Barrier(b int, mode uint32) {
	s.Op(b, "barrier", AttrNoDuplicate, s.T.Void, 80, s.M.I32(mode))
}

// Discard rejette le pixel courant si cond est vrai (op=82).
func (s *Shader) Discard(b int, cond V) {
	s.Op(b, "discard", AttrNoUnwind, s.T.Void, 82, cond)
}

// SampleF32 échantillonne une Texture2D bindless (dx.op.sample.f32, op=60).
func (s *Shader) SampleF32(b int, texHandle, smpHandle, u, v V) [4]V {
	fu := s.M.Undef(s.T.F32)
	iu := s.M.Undef(s.T.I32)
	ret := s.Op(b, "sample.f32", AttrReadOnly, s.T.ResRetF, 60,
		texHandle, smpHandle, u, v, fu, fu, iu, iu, iu, fu)
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// SampleLevelF32 échantillonne une Texture2D à un niveau de mip explicite (dx.op.sampleLevel.f32, op=62).
func (s *Shader) SampleLevelF32(b int, texHandle, smpHandle, u, v, lod V) [4]V {
	fu := s.M.Undef(s.T.F32)
	iu := s.M.Undef(s.T.I32)
	ret := s.Op(b, "sampleLevel.f32", AttrReadOnly, s.T.ResRetF, 62,
		texHandle, smpHandle, u, v, fu, fu, iu, iu, iu, lod)
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// TextureLoadF32 lit un texel 2D sans filtrage (dx.op.textureLoad.f32, op=66).
func (s *Shader) TextureLoadF32(b int, texHandle, mip, x, y V) [4]V {
	iu := s.M.Undef(s.T.I32)
	ret := s.Op(b, "textureLoad.f32", AttrReadOnly, s.T.ResRetF, 66,
		texHandle, mip, x, y, iu, iu, iu, iu)
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// TextureStoreF32 écrit un texel 2D dans une RWTexture2D UAV (dx.op.textureStore.f32, op=67).
func (s *Shader) TextureStoreF32(b int, uavHandle, x, y, r, g, bl, a V, mask uint8) {
	iu := s.M.Undef(s.T.I32)
	s.Op(b, "textureStore.f32", AttrNoUnwind, s.T.Void, 67,
		uavHandle, x, y, iu, r, g, bl, a, s.M.I8(mask))
}

// BufferLoadF32 lit 4 floats depuis un Buffer typé / structuré (dx.op.bufferLoad.f32, op=68).
func (s *Shader) BufferLoadF32(b int, handle, index, offset V) [4]V {
	ret := s.Op(b, "bufferLoad.f32", AttrReadOnly, s.T.ResRetF, 68, handle, index, offset)
	return [4]V{
		s.M.Extract(b, ret, 0),
		s.M.Extract(b, ret, 1),
		s.M.Extract(b, ret, 2),
		s.M.Extract(b, ret, 3),
	}
}

// WaveReadLaneFirst lit la valeur de la première lane active de la wave (dx.op.waveReadLaneFirst.i32, op=118).
func (s *Shader) WaveReadLaneFirst(b int, val V) V {
	s.Flags |= FlagWaveOps
	return s.Op(b, "waveReadLaneFirst.i32", AttrReadNone, s.T.I32, 118, val)
}

// WaveGetLaneIndex retourne l'index de la lane courante dans la wave (op=111).
func (s *Shader) WaveGetLaneIndex(b int) V {
	s.Flags |= FlagWaveOps
	return s.Op(b, "waveGetLaneIndex", AttrReadOnly, s.T.I32, 111)
}

// WaveReadLaneAt lit `val` depuis la lane `lane` de la wave (op=117).
func (s *Shader) WaveReadLaneAt(b int, val, lane V) V {
	s.Flags |= FlagWaveOps
	return s.Op(b, "waveReadLaneAt.i32", AttrNoUnwind, s.T.I32, 117, val, lane)
}

// WaveActiveBallot retourne les 32 premiers bits du masque des lanes actives où `cond` est vrai (op=116).
func (s *Shader) WaveActiveBallot(b int, cond V) V {
	s.Flags |= FlagWaveOps
	fourT := s.M.NamedStruct("dx.types.fouri32", []Ty{s.T.I32, s.T.I32, s.T.I32, s.T.I32})
	ret := s.Op(b, "waveActiveBallot", AttrNoUnwind, fourT, 116, cond)
	return s.M.Extract(b, ret, 0)
}

// SetMeshOutputCounts déclare le nombre de sommets et primitives d'un Mesh Shader (op=168).
func (s *Shader) SetMeshOutputCounts(b int, numVerts, numPrims V) {
	s.Op(b, "setMeshOutputCounts", AttrNoUnwind, s.T.Void, 168, numVerts, numPrims)
}

// EmitIndices émet les 3 indices d'un triangle dans un Mesh Shader (op=169).
func (s *Shader) EmitIndices(b int, primIdx, v0, v1, v2 V) {
	s.Op(b, "emitIndices", AttrNoUnwind, s.T.Void, 169, primIdx, v0, v1, v2)
}

// StoreVertexOutput écrit une composante float32 d'un sommet dans un Mesh Shader (op=171).
func (s *Shader) StoreVertexOutput(b int, sigID uint32, row V, col uint8, val, vtxIdx V) {
	s.Op(b, "storeVertexOutput.f32", AttrNoUnwind, s.T.Void, 171,
		s.M.I32(sigID), row, s.M.I8(col), val, vtxIdx)
}

// StoreVertexOutputI32 écrit une composante int32/uint32 d'un sommet dans un Mesh Shader (op=171).
func (s *Shader) StoreVertexOutputI32(b int, sigID uint32, row V, col uint8, val, vtxIdx V) {
	s.Op(b, "storeVertexOutput.i32", AttrNoUnwind, s.T.Void, 171,
		s.M.I32(sigID), row, s.M.I8(col), val, vtxIdx)
}

// UnaryBitsI32 émet une opération binaire unaire DXIL sur i32 (op=31: Countbits, 32: FirstbitLo, 33: FirstbitHi, 34: FirstbitSHi).
func (s *Shader) UnaryBitsI32(b int, op uint32, val V) V {
	return s.Op(b, "unaryBits.i32", AttrReadNone, s.T.I32, op, val)
}

// LegacyF16ToF32 convertit un demi-flottant IEEE-754 16-bit (dans les 16 bits bas d'un i32) en float32 (op=131).
func (s *Shader) LegacyF16ToF32(b int, val V) V {
	return s.Op(b, "legacyF16ToF32", AttrReadNone, s.T.F32, 131, val)
}

// DeclareLDS alloue un tableau de `dwords` uint32 en mémoire partagée de groupe (addrspace 3).
func (s *Shader) DeclareLDS(name string, dwords uint32) (V, Ty) {
	arrTy := s.M.Array(dwords, s.T.I32)
	return s.M.Global(name, arrTy, 3), arrTy
}

// Finish finalise les métadonnées DXIL SM 6.6, écrit le bitcode LLVM 3.7 et renvoie
// un conteneur DXBC complet et signé prêt pour D3D12.
func (s *Shader) Finish() []byte {
	i32MD := func(v uint32) *Md {
		return MDRef(s.M.MDValue(s.M.I32(v)))
	}
	i8MD := func(v uint8) *Md {
		return MDRef(s.M.MDValue(s.M.I8(v)))
	}
	emptyStr := MDRef(s.M.MDStr(""))

	// 1. Ressources déclarées (dx.resources + PSV0 bindings)
	var bindings []Binding
	var resMD *Md
	if len(s.RootCBVs) > 0 || len(s.RootSRVs) > 0 || len(s.RootUAVs) > 0 || s.Samplers > 0 {
		var srvsMD, uavsMD, cbvsMD, sampsMD *Md
		if len(s.RootCBVs) > 0 {
			cbTy := s.M.NamedStruct("struct.cb", []Ty{s.T.I32})
			cbUndef := MDRef(s.M.MDValue(s.M.Undef(s.M.Ptr(cbTy, 0))))
			var list []*Md
			for i, r := range s.RootCBVs {
				node := s.M.MDNode([]*Md{
					i32MD(uint32(i)), cbUndef, emptyStr,
					i32MD(r.space), i32MD(r.slot), i32MD(1), i32MD(65536), nil,
				})
				list = append(list, MDRef(node))
				bindings = append(bindings, Binding{Kind: 2, Space: r.space, Register: r.slot, DXILKind: 13})
			}
			cbvsMD = MDRef(s.M.MDNode(list))
		}
		if len(s.RootSRVs) > 0 {
			rawTy := s.M.NamedStruct("struct.ByteAddressBuffer", []Ty{s.T.I32})
			rawUndef := MDRef(s.M.MDValue(s.M.Undef(s.M.Ptr(rawTy, 0))))
			texTy := s.M.NamedStruct("class.Texture2D", []Ty{s.T.F32})
			texUndef := MDRef(s.M.MDValue(s.M.Undef(s.M.Ptr(texTy, 0))))
			var list []*Md
			for i, r := range s.RootSRVs {
				if r.isTex2D {
					// DXIL SRV Texture2D<float4>: kind=2, sampleCount=0, tags={0, 9 (F32)}
					tagNode := MDRef(s.M.MDNode([]*Md{i32MD(0), i32MD(9)}))
					node := s.M.MDNode([]*Md{
						i32MD(uint32(i)), texUndef, emptyStr,
						i32MD(r.space), i32MD(r.slot), i32MD(1), i32MD(2), i32MD(0), tagNode,
					})
					list = append(list, MDRef(node))
					bindings = append(bindings, Binding{Kind: 3, Space: r.space, Register: r.slot, DXILKind: 2})
				} else {
					node := s.M.MDNode([]*Md{
						i32MD(uint32(i)), rawUndef, emptyStr,
						i32MD(r.space), i32MD(r.slot), i32MD(1), i32MD(11), i32MD(0), nil,
					})
					list = append(list, MDRef(node))
					bindings = append(bindings, Binding{Kind: 4, Space: r.space, Register: r.slot, DXILKind: 11})
				}
			}
			srvsMD = MDRef(s.M.MDNode(list))
		}
		if len(s.RootUAVs) > 0 {
			uavTy := s.M.NamedStruct("struct.RWByteAddressBuffer", []Ty{s.T.I32})
			uavUndef := MDRef(s.M.MDValue(s.M.Undef(s.M.Ptr(uavTy, 0))))
			falseMD := MDRef(s.M.MDValue(s.M.Bool(false)))
			var list []*Md
			for i, r := range s.RootUAVs {
				node := s.M.MDNode([]*Md{
					i32MD(uint32(i)), uavUndef, emptyStr,
					i32MD(r.space), i32MD(r.slot), i32MD(1), i32MD(11),
					falseMD, falseMD, falseMD, nil,
				})
				list = append(list, MDRef(node))
				bindings = append(bindings, Binding{Kind: 7, Space: r.space, Register: r.slot, DXILKind: 11})
			}
			uavsMD = MDRef(s.M.MDNode(list))
		}
		if s.Samplers > 0 {
			smpTy := s.M.NamedStruct("struct.SamplerState", []Ty{s.T.I32})
			smpUndef := MDRef(s.M.MDValue(s.M.Undef(s.M.Ptr(smpTy, 0))))
			var list []*Md
			for i := uint32(0); i < s.Samplers; i++ {
				sk := uint32((s.CmpSamplers >> i) & 1)
				node := s.M.MDNode([]*Md{
					i32MD(i), smpUndef, emptyStr,
					i32MD(SamplerSpace), i32MD(i), i32MD(1), i32MD(sk), nil,
				})
				list = append(list, MDRef(node))
				bindings = append(bindings, Binding{Kind: 1, Space: SamplerSpace, Register: i, DXILKind: 14})
			}
			sampsMD = MDRef(s.M.MDNode(list))
		}
		rNode := s.M.MDNode([]*Md{srvsMD, uavsMD, cbvsMD, sampsMD})
		resMD = MDRef(rNode)
		s.M.NamedMD("dx.resources", []Md{rNode})
		sort.SliceStable(bindings, func(a, b int) bool {
			rank := func(k uint32) int {
				switch k {
				case 2:
					return 0
				case 1:
					return 1
				default:
					return 2
				}
			}
			return rank(bindings[a].Kind) < rank(bindings[b].Kind)
		})
	}

	// 2. ViewIdState (étages graphiques uniquement)
	isGraphics := s.Stage != StageCS
	if isGraphics {
		countScalars := func(els []SigElement) uint32 {
			var m uint32
			for _, e := range els {
				if e.HasRow {
					if end := e.Row*4 + uint32(e.Col+e.Cols); end > m {
						m = end
					}
				}
			}
			return m
		}
		ni := countScalars(s.Inputs)
		no := countScalars(s.Outputs)
		view := []uint32{ni, no}
		if s.Mesh != nil {
			view = append(view, countScalars(s.Prims))
		}
		wordsPerIn := (no + 31) / 32
		for i := uint32(0); i < ni; i++ {
			for k := uint32(0); k < wordsPerIn; k++ {
				rem := no - 32*k
				if rem >= 32 {
					view = append(view, 0xFFFFFFFF)
				} else {
					view = append(view, (1<<rem)-1)
				}
			}
		}
		if s.GSMaxVtx > 0 {
			view = append(view, 0, 0, 0)
		}
		arrTy := s.M.Array(uint32(len(view)), s.T.I32)
		elems := make([]V, len(view))
		for i, v := range view {
			elems[i] = s.M.I32(v)
		}
		arrVal := s.M.Aggregate(arrTy, elems)
		viewNode := s.M.MDNode([]*Md{MDRef(s.M.MDValue(arrVal))})
		s.M.NamedMD("dx.viewIdState", []Md{viewNode})
	}

	// 3. Signatures MD
	if s.Stage == StagePS {
		SameModePerRow(s.Inputs, true)
	} else {
		SameModePerRow(s.Outputs, false)
	}
	buildSigMD := func(els []SigElement) *Md {
		if len(els) == 0 {
			return nil
		}
		list := make([]*Md, 0, len(els))
		for id, e := range els {
			idxNode := MDRef(s.M.MDNode([]*Md{i32MD(e.Index)}))
			var usageNode *Md
			if e.Usage != 0 {
				usageNode = MDRef(s.M.MDNode([]*Md{i32MD(3), i32MD(uint32(e.Usage))}))
			}
			regVal := uint32(0xFFFFFFFF)
			colVal := uint8(0xFF)
			if e.HasRow {
				regVal = e.Row
				colVal = e.Col
			}
			elemNode := s.M.MDNode([]*Md{
				i32MD(uint32(id)),
				MDRef(s.M.MDStr(e.Name)),
				i8MD(e.Comp),
				i8MD(e.Kind),
				idxNode,
				i8MD(e.Interp),
				i32MD(1),
				i8MD(e.Cols),
				i32MD(regVal),
				i8MD(colVal),
				usageNode,
			})
			list = append(list, MDRef(elemNode))
		}
		return MDRef(s.M.MDNode(list))
	}
	var sigsMD *Md
	if isGraphics {
		sNode := s.M.MDNode([]*Md{buildSigMD(s.Inputs), buildSigMD(s.Outputs), buildSigMD(s.Prims)})
		sigsMD = MDRef(sNode)
	}

	// 4. Propriétés du point d'entrée (flags, threads, mesh, gs, waveSize)
	if s.Stage == StagePS {
		for _, o := range s.Outputs {
			if o.Kind == 20 {
				s.Flags |= FlagStencilRef
			}
		}
	}
	var props []*Md
	if s.Flags != 0 {
		props = append(props, i32MD(0), MDRef(s.M.MDValue(s.M.IntConst(s.T.I64, int64(s.Flags)))))
	}
	if s.Stage == StageCS || s.Stage == StageMS {
		tx, ty, tz := s.Threads[0], s.Threads[1], s.Threads[2]
		if tx == 0 {
			tx = 1
		}
		if ty == 0 {
			ty = 1
		}
		if tz == 0 {
			tz = 1
		}
		tNode := MDRef(s.M.MDNode([]*Md{i32MD(tx), i32MD(ty), i32MD(tz)}))
		if s.Mesh != nil {
			props = append(props, i32MD(9), MDRef(s.M.MDNode([]*Md{
				tNode, i32MD(s.Mesh.MaxVertices), i32MD(s.Mesh.MaxPrimitives), i32MD(uint32(s.Mesh.Topology)), i32MD(0),
			})))
		} else {
			props = append(props, i32MD(4), tNode)
		}
	}
	if s.GSMaxVtx > 0 {
		props = append(props, i32MD(1), MDRef(s.M.MDNode([]*Md{
			i32MD(3), i32MD(s.GSMaxVtx), i32MD(1), i32MD(5), i32MD(1),
		})))
	}
	if s.WaveSize > 0 {
		props = append(props, i32MD(11), MDRef(s.M.MDNode([]*Md{i32MD(s.WaveSize)})))
	}
	var propsMD *Md
	if len(props) > 0 {
		propsMD = MDRef(s.M.MDNode(props))
	}

	entryNode := s.M.MDNode([]*Md{
		MDRef(s.M.MDValue(s.MainFn)),
		MDRef(s.M.MDStr("main")),
		sigsMD,
		resMD,
		propsMD,
	})

	identNode := s.M.MDNode([]*Md{MDRef(s.M.MDStr("gta-vi-astral"))})
	s.M.NamedMD("llvm.ident", []Md{identNode})
	verNode := s.M.MDNode([]*Md{i32MD(1), i32MD(6)})
	s.M.NamedMD("dx.version", []Md{verNode})
	s.M.NamedMD("dx.valver", []Md{verNode})

	stageName := "ps"
	switch s.Stage {
	case StageVS:
		stageName = "vs"
	case StageGS:
		stageName = "gs"
	case StageCS:
		stageName = "cs"
	case StageMS:
		stageName = "ms"
	}
	smNode := s.M.MDNode([]*Md{MDRef(s.M.MDStr(stageName)), i32MD(6), i32MD(6)})
	s.M.NamedMD("dx.shaderModel", []Md{smNode})
	s.M.NamedMD("dx.entryPoints", []Md{entryNode})

	// 5. Bitcode LLVM 3.7 + en-tête DXIL (24 octets)
	bitcode := s.M.Write()
	dxilChunk := make([]byte, 24+len(bitcode))
	binary.LittleEndian.PutUint32(dxilChunk[0:4], (uint32(s.Stage)<<16)|0x66)
	binary.LittleEndian.PutUint32(dxilChunk[4:8], uint32((24+len(bitcode))/4))
	copy(dxilChunk[8:12], "DXIL")
	binary.LittleEndian.PutUint32(dxilChunk[12:16], 0x106)
	binary.LittleEndian.PutUint32(dxilChunk[16:20], 16)
	binary.LittleEndian.PutUint32(dxilChunk[20:24], uint32(len(bitcode)))
	copy(dxilChunk[24:], bitcode)

	// 6. SFI0, ISG1, OSG1, PSG1, PSV0, HASH -> conteneur DXBC signé
	var sfi uint64
	if s.Flags&FlagUAVsEveryStage != 0 {
		sfi |= 0x4
	}
	if s.Flags&FlagStencilRef != 0 {
		sfi |= 0x200
	}
	if s.Flags&FlagTypedUAVLoads != 0 {
		sfi |= 0x800
	}
	if s.Flags&FlagROVs != 0 {
		sfi |= 0x1000
	}
	if s.Flags&FlagWaveOps != 0 {
		sfi |= 0x4000
	}
	if s.Flags&FlagInt64 != 0 {
		sfi |= 0x8000
	}
	if s.Flags&FlagResourceHeap != 0 {
		sfi |= 0x2000000
	}
	if s.Flags&FlagSamplerHeap != 0 {
		sfi |= 0x4000000
	}
	if s.Flags&FlagAtomic64Typed != 0 {
		sfi |= 0x400000
	}
	if s.Flags&FlagAtomic64Heap != 0 {
		sfi |= 0x10000000
	}
	var sfi0 [8]byte
	binary.LittleEndian.PutUint64(sfi0[:], sfi)

	isg1 := BuildSignature(s.Inputs, true)
	osg1 := BuildSignature(s.Outputs, false)

	var psvFlag bool
	if s.Stage == StagePS {
		for _, o := range s.Outputs {
			if o.Kind >= 17 && o.Kind <= 19 {
				psvFlag = true
				break
			}
		}
	} else if s.Stage == StageVS || s.Stage == StageGS {
		for _, o := range s.Outputs {
			if o.Kind == 3 {
				psvFlag = true
				break
			}
		}
	}
	psv0 := BuildPSV(PSVInfo{
		Stage:    uint8(s.Stage),
		Flag:     psvFlag,
		Inputs:   s.Inputs,
		Outputs:  s.Outputs,
		Prims:    s.Prims,
		Mesh:     s.Mesh,
		GSMaxVtx: s.GSMaxVtx,
		Bindings: bindings,
		Threads:  s.Threads,
		WaveSize: s.WaveSize,
	})
	var hashPart [20]byte
	parts := []ContainerPart{
		{FourCC: [4]byte{'S', 'F', 'I', '0'}, Data: sfi0[:]},
		{FourCC: [4]byte{'I', 'S', 'G', '1'}, Data: isg1},
		{FourCC: [4]byte{'O', 'S', 'G', '1'}, Data: osg1},
	}
	if s.Mesh != nil {
		parts = append(parts, ContainerPart{FourCC: [4]byte{'P', 'S', 'G', '1'}, Data: BuildSignature(s.Prims, false)})
	}
	parts = append(parts,
		ContainerPart{FourCC: [4]byte{'P', 'S', 'V', '0'}, Data: psv0},
		ContainerPart{FourCC: [4]byte{'H', 'A', 'S', 'H'}, Data: hashPart[:]},
		ContainerPart{FourCC: [4]byte{'D', 'X', 'I', 'L'}, Data: dxilChunk},
	)
	return BuildContainer(parts)
}
