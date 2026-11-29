// Package dxil implémente un générateur pur Go de shaders DirectX Intermediate Language
// (DXIL SM 6.6 / bitcode LLVM 3.7) et de conteneurs DXBC auto-signés pour D3D12.
//
// Ce package contourne entièrement FXC (d3dcompiler_47.dll) et DXC (dxcompiler.dll) :
// il produit directement un conteneur DXBC valide (SFI0, ISG1, OSG1, PSV0, HASH, DXIL)
// en quelques millisecondes par shader, avec support natif du bindless SM 6.6,
// des Compute Shaders et des Mesh Shaders.
package dxil

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"sort"
)

// SigElement décrit un élément d'entrée ou de sortie de signature DXIL (ISG1 / OSG1 / PSG1).
type SigElement struct {
	Name   string
	Index  uint32
	Kind   uint8 // DXIL semantic kind (0=arbitrary, 1=VertexID, 2=InstanceID, 3=Position, 16=Target, 17=Depth...)
	Comp   uint8 // DXIL component type (1=i1, 4=i32, 5=u32, 9=f32)
	Interp uint8 // DXIL interpolation mode (0=undefined, 1=constant, 2=linear, 4=linear_noperspective...)
	HasRow bool
	Row    uint32
	Col    uint8
	Cols   uint8
	Usage  uint8 // Masque des composantes lues/écrites relatif à Col
}

func (e SigElement) systemValue() uint32 {
	switch e.Kind {
	case 1:
		return 6 // SV_VertexID
	case 2:
		return 8 // SV_InstanceID
	case 3:
		return 1 // SV_Position
	case 4:
		return 4 // SV_RenderTargetArrayIndex
	case 5:
		return 5 // SV_ViewportArrayIndex
	case 6:
		return 2 // SV_ClipDistance
	case 7:
		return 3 // SV_CullDistance
	case 10:
		return 7 // SV_PrimitiveID
	case 12:
		return 10 // SV_SampleIndex
	case 13:
		return 9 // SV_IsFrontFace
	case 14:
		return 66 // SV_Coverage
	case 15:
		return 70 // SV_InnerCoverage
	case 16:
		return 64 // SV_Target
	case 17:
		return 65 // SV_Depth
	case 18:
		return 68 // SV_DepthLessEqual
	case 19:
		return 67 // SV_DepthGreaterEqual
	case 20:
		return 69 // SV_StencilRef
	case 30:
		return 25 // SV_CullPrimitive
	default:
		return 0
	}
}

func (e SigElement) sigComp() uint32 {
	switch e.Comp {
	case 1, 5:
		return 1 // uint / bool
	case 4:
		return 2 // sint
	case 9:
		return 3 // float
	default:
		return 0
	}
}

func (e SigElement) mask() uint8 {
	return ((uint8(1) << e.Cols) - 1) << e.Col
}

// SameModePerRow harmonise le mode d'interpolation au sein d'une même ligne de registre DXIL.
func SameModePerRow(elems []SigElement, isInput bool) {
	isFree := func(e SigElement) bool {
		return e.Kind == 0 && e.Comp == 9 && !(isInput && e.Usage != 0)
	}
	rowSet := map[uint32]struct{}{}
	for _, e := range elems {
		if e.HasRow {
			rowSet[e.Row] = struct{}{}
		}
	}
	for row := range rowSet {
		var mode uint8
		conflict := false
		for _, e := range elems {
			if e.HasRow && e.Row == row && !isFree(e) && e.Interp != 0 {
				if mode == 0 {
					mode = e.Interp
				} else if mode != e.Interp {
					conflict = true
					break
				}
			}
		}
		if mode == 0 || conflict {
			continue
		}
		for i := range elems {
			if elems[i].HasRow && elems[i].Row == row && isFree(elems[i]) {
				elems[i].Interp = mode
			}
		}
	}
}

// BuildSignature sérialise une section ISG1 / OSG1 / PSG1 au format DXBC Validator 1.6.
func BuildSignature(elems []SigElement, isInput bool) []byte {
	var out bytes.Buffer
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], v)
		out.Write(b[:])
	}
	writeU32(uint32(len(elems)))
	writeU32(8)

	offsets := make([]uint32, len(elems))
	nextOff := uint32(8 + 32*len(elems))
	var names []string
	for i, e := range elems {
		shared := -1
		if e.Kind != 0 {
			for j := 0; j < i; j++ {
				if elems[j].Kind == e.Kind {
					shared = j
					break
				}
			}
		}
		if shared >= 0 {
			offsets[i] = offsets[shared]
		} else {
			offsets[i] = nextOff
			nextOff += uint32(len(e.Name)) + 1
			names = append(names, e.Name)
		}
	}

	order := make([]int, len(elems))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ra, rb := uint32(0xFFFFFFFF), uint32(0xFFFFFFFF)
		if elems[order[a]].HasRow {
			ra = elems[order[a]].Row
		}
		if elems[order[b]].HasRow {
			rb = elems[order[b]].Row
		}
		return ra < rb
	})

	for _, i := range order {
		e := elems[i]
		used := e.Usage << e.Col
		rw := used
		if !isInput {
			rw = (^used) & 0x0F
		}
		reg := uint32(0xFFFFFFFF)
		if e.HasRow {
			reg = e.Row
		}
		writeU32(0) // Stream
		writeU32(offsets[i])
		writeU32(e.Index)
		writeU32(e.systemValue())
		writeU32(e.sigComp())
		writeU32(reg)
		out.Write([]byte{e.mask(), rw, 0, 0})
		writeU32(0) // MinPrecision
	}
	for _, n := range names {
		out.WriteString(n)
		out.WriteByte(0)
	}
	return out.Bytes()
}

// Binding décrit une ressource liée dans la section PSV0.
type Binding struct {
	Kind     uint32 // PSV resource type: 1=Sampler, 2=CBV, 4=SRV Raw, 7=UAV Raw
	Space    uint32
	Register uint32
	DXILKind uint32 // DXIL resource kind: 11=RawBuffer, 13=CBuffer, 14=Sampler
}

// MeshInfo décrit les paramètres d'un Mesh Shader DXIL.
type MeshInfo struct {
	MaxVertices   uint32
	MaxPrimitives uint32
	Topology      uint8 // 1=line, 2=triangle
	SharedBytes   uint32
}

// PSVInfo contient les métadonnées de validation pipeline (PSV0 version 2 / Validator 1.6).
type PSVInfo struct {
	Stage    uint8 // 0=PS, 1=VS, 2=GS, 5=CS, 13=MS
	Flag     bool  // VS: écrit SV_Position ; PS: écrit SV_Depth
	Inputs   []SigElement
	Outputs  []SigElement
	Prims    []SigElement
	Mesh     *MeshInfo
	GSMaxVtx uint32
	Bindings []Binding
	Threads  [3]uint32
	WaveSize uint32 // 0 = non spécifié
}

// BuildPSV génère la section PSV0 (RuntimeInfo v2) conforme au DXIL Validator 1.6.
func BuildPSV(p PSVInfo) []byte {
	countVectors := func(els []SigElement) uint32 {
		var m uint32
		for _, e := range els {
			if e.HasRow && e.Row+1 > m {
				m = e.Row + 1
			}
		}
		return m
	}
	inVecs := countVectors(p.Inputs)
	outVecs := countVectors(p.Outputs)

	var out bytes.Buffer
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], v)
		out.Write(b[:])
	}

	writeU32(48) // sizeof(PSVRuntimeInfo2)
	var info [48]byte
	if p.Flag {
		info[0] = 1
	}
	if p.Stage == 0 {
		for _, e := range p.Inputs {
			if e.Interp == 6 || e.Interp == 7 || e.Kind == 12 {
				info[1] = 1
				break
			}
		}
	}
	minWave, maxWave := uint32(0), uint32(0xFFFFFFFF)
	if p.WaveSize > 0 {
		minWave, maxWave = p.WaveSize, p.WaveSize
	}
	binary.LittleEndian.PutUint32(info[16:20], minWave)
	binary.LittleEndian.PutUint32(info[20:24], maxWave)
	info[24] = p.Stage
	for k := 0; k < 3; k++ {
		binary.LittleEndian.PutUint32(info[36+4*k:40+4*k], p.Threads[k])
	}
	info[28] = uint8(len(p.Inputs))
	info[29] = uint8(len(p.Outputs))
	info[31] = uint8(inVecs)
	info[32] = uint8(outVecs)
	if p.Mesh != nil {
		binary.LittleEndian.PutUint32(info[0:4], p.Mesh.SharedBytes)
		binary.LittleEndian.PutUint16(info[12:14], uint16(p.Mesh.MaxVertices))
		binary.LittleEndian.PutUint16(info[14:16], uint16(p.Mesh.MaxPrimitives))
		info[26] = uint8(countVectors(p.Prims))
		info[27] = p.Mesh.Topology
		info[30] = uint8(len(p.Prims))
	}
	if p.GSMaxVtx > 0 {
		binary.LittleEndian.PutUint32(info[0:4], 3) // input: triangle
		binary.LittleEndian.PutUint32(info[4:8], 5) // output: triangle strip
		binary.LittleEndian.PutUint32(info[8:12], 1)
		if p.Flag {
			info[12] = 1
		}
		binary.LittleEndian.PutUint16(info[26:28], uint16(p.GSMaxVtx))
	}
	out.Write(info[:])

	writeU32(uint32(len(p.Bindings)))
	if len(p.Bindings) > 0 {
		writeU32(24) // sizeof(PSVResourceBindInfo1)
		for _, b := range p.Bindings {
			writeU32(b.Kind)
			writeU32(b.Space)
			writeU32(b.Register)
			writeU32(b.Register)
			writeU32(b.DXILKind)
			writeU32(0)
		}
	}

	strTab := []byte{0}
	var idxTab []uint32
	type psvElem struct {
		nameOff uint32
		idxOff  uint32
		start   uint8
		cols    uint8
		e       SigElement
	}
	var elems []psvElem
	addElems := func(list []SigElement) {
		for _, e := range list {
			var nameOff uint32
			if e.Kind == 0 {
				needle := append([]byte(e.Name), 0)
				if pos := bytes.Index(strTab, needle); pos >= 0 {
					nameOff = uint32(pos)
				} else {
					nameOff = uint32(len(strTab))
					strTab = append(strTab, needle...)
				}
			}
			idxOff := uint32(len(idxTab))
			foundIdx := false
			for j, v := range idxTab {
				if v == e.Index {
					idxOff = uint32(j)
					foundIdx = true
					break
				}
			}
			if !foundIdx {
				idxTab = append(idxTab, e.Index)
			}
			var start, alloc uint8
			if e.HasRow {
				start = uint8(e.Row)
				alloc = 0x40 | (e.Col << 4)
			}
			elems = append(elems, psvElem{nameOff: nameOff, idxOff: idxOff, start: start, cols: e.Cols | alloc, e: e})
		}
	}
	addElems(p.Inputs)
	addElems(p.Outputs)
	addElems(p.Prims)

	for len(strTab)%4 != 0 {
		strTab = append(strTab, 0)
	}
	writeU32(uint32(len(strTab)))
	out.Write(strTab)
	writeU32(uint32(len(idxTab)))
	for _, v := range idxTab {
		writeU32(v)
	}
	if len(elems) > 0 {
		writeU32(16) // sizeof(PSVSignatureElement0)
		for _, el := range elems {
			writeU32(el.nameOff)
			writeU32(el.idxOff)
			out.Write([]byte{1, el.start, el.cols, el.e.Kind, uint8(el.e.sigComp()), el.e.Interp, 0, 0})
		}
	}

	if inVecs > 0 && outVecs > 0 {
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
		ni := countScalars(p.Inputs)
		no := countScalars(p.Outputs)
		per := (outVecs*4 + 31) / 32
		for i := uint32(0); i < inVecs*4; i++ {
			for k := uint32(0); k < per; k++ {
				var bcount uint32
				if i < ni && no > 32*k {
					bcount = no - 32*k
					if bcount > 32 {
						bcount = 32
					}
				}
				var mask uint32
				if bcount == 32 {
					mask = 0xFFFFFFFF
				} else if bcount > 0 {
					mask = (1 << bcount) - 1
				}
				writeU32(mask)
			}
		}
	}

	return out.Bytes()
}

// ContainerPart représente une section nommée dans un conteneur DXBC.
type ContainerPart struct {
	FourCC [4]byte
	Data   []byte
}

// BuildContainer assemble les sections dans un conteneur DXBC complet et calcule son hash MD5 D3D12.
func BuildContainer(parts []ContainerPart) []byte {
	tableSize := 0x20 + 4*len(parts)
	total := tableSize
	for _, p := range parts {
		total += 8 + len(p.Data)
	}
	out := make([]byte, 0, total)
	out = append(out, 'D', 'X', 'B', 'C')
	out = append(out, make([]byte, 16)...) // Hash placeholder [4:20]
	var b2 [2]byte
	var b4 [4]byte
	binary.LittleEndian.PutUint16(b2[:], 1)
	out = append(out, b2[:]...)
	binary.LittleEndian.PutUint16(b2[:], 0)
	out = append(out, b2[:]...)
	binary.LittleEndian.PutUint32(b4[:], uint32(total))
	out = append(out, b4[:]...)
	binary.LittleEndian.PutUint32(b4[:], uint32(len(parts)))
	out = append(out, b4[:]...)

	off := uint32(tableSize)
	for _, p := range parts {
		binary.LittleEndian.PutUint32(b4[:], off)
		out = append(out, b4[:]...)
		off += uint32(8 + len(p.Data))
	}
	for _, p := range parts {
		out = append(out, p.FourCC[:]...)
		binary.LittleEndian.PutUint32(b4[:], uint32(len(p.Data)))
		out = append(out, b4[:]...)
		out = append(out, p.Data...)
	}

	digest := HashDXBC(out[20:])
	copy(out[4:20], digest[:])
	return out
}

// HashDXBC calcule le digest MD5 spécifique vérifié par D3D12 sur un conteneur DXBC
// (le dernier bloc place la taille en bits au début et 2*len+1 à la fin).
func HashDXBC(data []byte) [16]byte {
	n := len(data)
	left := n % 64
	tail := make([]byte, 0, 128)
	var b4 [4]byte
	if left < 56 {
		binary.LittleEndian.PutUint32(b4[:], uint32(n)<<3)
		tail = append(tail, b4[:]...)
		tail = append(tail, data[n-left:]...)
		tail = append(tail, 0x80)
		for len(tail) < 60 {
			tail = append(tail, 0)
		}
	} else {
		tail = append(tail, data[n-left:]...)
		tail = append(tail, 0x80)
		for len(tail) < 64 {
			tail = append(tail, 0)
		}
		binary.LittleEndian.PutUint32(b4[:], uint32(n)<<3)
		tail = append(tail, b4[:]...)
		for len(tail) < 124 {
			tail = append(tail, 0)
		}
	}
	binary.LittleEndian.PutUint32(b4[:], (uint32(n)<<1)|1)
	tail = append(tail, b4[:]...)

	state := [4]uint32{0x67452301, 0xEFCDAB89, 0x98BADCFE, 0x10325476}
	for off := 0; off < n-left; off += 64 {
		md5Block(&state, data[off:off+64])
	}
	for off := 0; off < len(tail); off += 64 {
		md5Block(&state, tail[off:off+64])
	}
	var out [16]byte
	for i, s := range state {
		binary.LittleEndian.PutUint32(out[4*i:4*i+4], s)
	}
	return out
}

var md5Shift = [16]int{7, 12, 17, 22, 5, 9, 14, 20, 4, 11, 16, 23, 6, 10, 15, 21}

var md5K = [64]uint32{
	0xd76aa478, 0xe8c7b756, 0x242070db, 0xc1bdceee,
	0xf57c0faf, 0x4787c62a, 0xa8304613, 0xfd469501,
	0x698098d8, 0x8b44f7af, 0xffff5bb1, 0x895cd7be,
	0x6b901122, 0xfd987193, 0xa679438e, 0x49b40821,
	0xf61e2562, 0xc040b340, 0x265e5a51, 0xe9b6c7aa,
	0xd62f105d, 0x02441453, 0xd8a1e681, 0xe7d3fbc8,
	0x21e1cde6, 0xc33707d6, 0xf4d50d87, 0x455a14ed,
	0xa9e3e905, 0xfcefa3f8, 0x676f02d9, 0x8d2a4c8a,
	0xfffa3942, 0x8771f681, 0x6d9d6122, 0xfde5380c,
	0xa4beea44, 0x4bdecfa9, 0xf6bb4b60, 0xbebfbc70,
	0x289b7ec6, 0xeaa127fa, 0xd4ef3085, 0x04881d05,
	0xd9d4d039, 0xe6db99e5, 0x1fa27cf8, 0xc4ac5665,
	0xf4292244, 0x432aff97, 0xab9423a7, 0xfc93a039,
	0x655b59c3, 0x8f0ccc92, 0xffeff47d, 0x85845dd1,
	0x6fa87e4f, 0xfe2ce6e0, 0xa3014314, 0x4e0811a1,
	0xf7537e82, 0xbd3af235, 0x2ad7d2bb, 0xeb86d391,
}

func md5Block(state *[4]uint32, block []byte) {
	var x [16]uint32
	for i := 0; i < 16; i++ {
		x[i] = binary.LittleEndian.Uint32(block[4*i : 4*i+4])
	}
	a, b, c, d := state[0], state[1], state[2], state[3]
	for i := 0; i < 64; i++ {
		var f uint32
		var g int
		switch i / 16 {
		case 0:
			f = (b & c) | (^b & d)
			g = i
		case 1:
			f = (d & b) | (^d & c)
			g = (5*i + 1) % 16
		case 2:
			f = b ^ c ^ d
			g = (3*i + 5) % 16
		default:
			f = c ^ (b | ^d)
			g = (7 * i) % 16
		}
		rot := bits.RotateLeft32(a+f+md5K[i]+x[g], md5Shift[(i/16)*4+i%4])
		a, b, c, d = d, b+rot, b, c
	}
	state[0] += a
	state[1] += b
	state[2] += c
	state[3] += d
}
