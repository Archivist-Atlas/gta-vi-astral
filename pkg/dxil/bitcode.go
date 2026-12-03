package dxil

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Ty identifie un type dans un Module LLVM 3.7 / DXIL.
type Ty uint32

type tyKind uint8

const (
	tyVoid tyKind = iota
	tyInt
	tyFloat
	tyPtr
	tyStruct
	tyArray
	tyFunc
)

type typeDef struct {
	kind   tyKind
	bits   uint32   // tyInt
	point  Ty       // tyPtr / tyArray / tyFunc ret
	space  uint32   // tyPtr address space
	length uint32   // tyArray
	name   string   // tyStruct (optional)
	fields []Ty     // tyStruct / tyFunc params
}

// VKind discrimine les quatre catégories de valeurs d'un Module.
type VKind uint8

const (
	VGlobal VKind = iota
	VFunc
	VConst
	VInst
)

// V est une référence symbolique vers une valeur SSA, une constante, une fonction ou une globale.
type V struct {
	Kind VKind
	ID   uint32
}

// Md identifie un nœud de métadonnées LLVM 3.7.
type Md uint32

type globalVar struct {
	name    string
	ty      Ty
	ptr     Ty
	space   uint32
	hasInit bool
	initID  uint32
}

type constKind uint8

const (
	constInt constKind = iota
	constFloat
	constUndef
	constAggregate
)

type constDef struct {
	ty    Ty
	kind  constKind
	ival  int64
	fbits uint32
	elems []uint32
}

// Bin représente un opcode binaire LLVM 3.7 (entiers et flottants).
type Bin uint64

const (
	BinAdd  Bin = 0
	BinSub  Bin = 1
	BinMul  Bin = 2
	BinUDiv Bin = 3
	BinSDiv Bin = 4
	BinURem Bin = 5
	BinShl  Bin = 7
	BinLShr Bin = 8
	BinAShr Bin = 9
	BinAnd  Bin = 10
	BinOr   Bin = 11
	BinXor  Bin = 12
)

// Rmw représente une opération atomique LLVM 3.7 (`atomicrmw`).
type Rmw uint64

const (
	RmwXchg Rmw = 0
	RmwAdd  Rmw = 1
	RmwSub  Rmw = 2
	RmwAnd  Rmw = 3
	RmwOr   Rmw = 5
	RmwXor  Rmw = 6
	RmwMax  Rmw = 7
	RmwMin  Rmw = 8
	RmwUMax Rmw = 9
	RmwUMin Rmw = 10
)

// Cast représente une conversion LLVM 3.7.
type Cast uint64

const (
	CastTrunc   Cast = 0
	CastZExt    Cast = 1
	CastSExt    Cast = 2
	CastFpToUi  Cast = 3
	CastFpToSi  Cast = 4
	CastUiToFp  Cast = 5
	CastSiToFp  Cast = 6
	CastBitcast Cast = 11
)

// Prédicats de comparaison LLVM 3.7 (flottants 0..15, entiers 32..41).
const (
	PredFalse uint8 = 0
	PredOEQ   uint8 = 1
	PredOGT   uint8 = 2
	PredOGE   uint8 = 3
	PredOLT   uint8 = 4
	PredOLE   uint8 = 5
	PredORD   uint8 = 7
	PredUNO   uint8 = 8
	PredUEQ   uint8 = 9
	PredUGT   uint8 = 10
	PredUGE   uint8 = 11
	PredULT   uint8 = 12
	PredULE   uint8 = 13
	PredUNE   uint8 = 14
	PredTrue  uint8 = 15
	PredEQ    uint8 = 32
	PredNE    uint8 = 33
	PredUGTI  uint8 = 34
	PredUGEI  uint8 = 35
	PredULTI  uint8 = 36
	PredULEI  uint8 = 37
	PredSGT   uint8 = 38
	PredSGE   uint8 = 39
	PredSLT   uint8 = 40
	PredSLE   uint8 = 41
)

// Attr définit les attributs d'une déclaration dx.op.*.
type Attr uint8

const (
	AttrNone        Attr = 0
	AttrReadNone    Attr = 1
	AttrNoUnwind    Attr = 2
	AttrReadOnly    Attr = 3
	AttrNoDuplicate Attr = 4
)

type funcDef struct {
	name string
	ty   Ty
	ret  Ty
	attr Attr
	body bool
}

type opKind uint8

const (
	opBin opKind = iota
	opCast
	opCmp
	opSelect
	opExtract
	opCall
	opPhi
	opGep
	opLoad
	opStore
	opAtomicRmw
	opCmpXchg
)

// PhiIncoming associe une valeur SSA entrante au bloc prédécesseur d'un nœud Phi.
type PhiIncoming struct {
	Val   V
	Block int
}

type instDef struct {
	ty       Ty
	kind     opKind
	bin      Bin
	rmw      Rmw
	castOp   Cast
	pred     uint8
	a, b, c  V
	extract  uint32
	funcID   uint32
	args     []V
	incoming []PhiIncoming
	gepTy    Ty
}

// TermKind indique la fin d'un bloc de base.
type TermKind uint8

const (
	TermNone TermKind = iota
	TermRet
	TermBr
	TermCondBr
)

// Term est le terminateur d'un bloc de base.
type Term struct {
	Kind  TermKind
	Cond  V
	True  int
	False int
}

type blockDef struct {
	phis []uint32
	body []uint32
	term Term
}

type mdKind uint8

const (
	mdStr mdKind = iota
	mdValue
	mdNode
)

type mdDef struct {
	kind mdKind
	str  string
	ty   Ty
	val  V
	ops  []*Md
}

type namedMD struct {
	name  string
	nodes []Md
}

// Module construit un module LLVM 3.7 et le sérialise en bitcode non abrégé compatible DXIL.
type Module struct {
	types   []typeDef
	globals []globalVar
	funcs   []funcDef
	consts  []constDef
	insts   []instDef
	blocks  []blockDef
	mds     []mdDef
	named   []namedMD

	// Caches de déduplication
	funcByName map[string]uint32
	typeKey    map[string]Ty
	constKey   map[string]uint32
	strMDKey   map[string]Md
}

// NewModule crée un Module DXIL vide.
func NewModule() *Module {
	return &Module{
		funcByName: make(map[string]uint32),
		typeKey:    make(map[string]Ty),
		constKey:   make(map[string]uint32),
		strMDKey:   make(map[string]Md),
	}
}

func (m *Module) internType(key string, def typeDef) Ty {
	if id, ok := m.typeKey[key]; ok {
		return id
	}
	id := Ty(len(m.types))
	m.types = append(m.types, def)
	m.typeKey[key] = id
	return id
}

func (m *Module) Void() Ty         { return m.internType("void", typeDef{kind: tyVoid}) }
func (m *Module) Float() Ty        { return m.internType("float", typeDef{kind: tyFloat}) }
func (m *Module) Int(bits uint32) Ty { return m.internType(fmt.Sprintf("i%d", bits), typeDef{kind: tyInt, bits: bits}) }
func (m *Module) Ptr(point Ty, space uint32) Ty {
	return m.internType(fmt.Sprintf("ptr:%d:%d", point, space), typeDef{kind: tyPtr, point: point, space: space})
}
func (m *Module) Array(n uint32, elem Ty) Ty {
	return m.internType(fmt.Sprintf("arr:%d:%d", n, elem), typeDef{kind: tyArray, length: n, point: elem})
}
func (m *Module) NamedStruct(name string, fields []Ty) Ty {
	key := fmt.Sprintf("ns:%s:%v", name, fields)
	cp := append([]Ty(nil), fields...)
	return m.internType(key, typeDef{kind: tyStruct, name: name, fields: cp})
}
func (m *Module) AnonStruct(fields []Ty) Ty {
	key := fmt.Sprintf("as:%v", fields)
	cp := append([]Ty(nil), fields...)
	return m.internType(key, typeDef{kind: tyStruct, fields: cp})
}
func (m *Module) FuncTy(ret Ty, params []Ty) Ty {
	key := fmt.Sprintf("fn:%d:%v", ret, params)
	cp := append([]Ty(nil), params...)
	return m.internType(key, typeDef{kind: tyFunc, point: ret, fields: cp})
}

func (m *Module) isVoid(t Ty) bool { return m.types[t].kind == tyVoid }

// ValueType retourne le type d'une valeur V.
func (m *Module) ValueType(v V) Ty {
	switch v.Kind {
	case VGlobal:
		return m.globals[v.ID].ptr
	case VFunc:
		return m.Ptr(m.funcs[v.ID].ty, 0)
	case VConst:
		return m.consts[v.ID].ty
	case VInst:
		return m.insts[v.ID].ty
	default:
		return 0
	}
}

func (m *Module) Function(name string, fty Ty, attr Attr, hasBody bool) V {
	if id, ok := m.funcByName[name]; ok {
		return V{Kind: VFunc, ID: id}
	}
	id := uint32(len(m.funcs))
	m.funcs = append(m.funcs, funcDef{
		name: name,
		ty:   fty,
		ret:  m.types[fty].point,
		attr: attr,
		body: hasBody,
	})
	m.funcByName[name] = id
	return V{Kind: VFunc, ID: id}
}

func (m *Module) internConst(key string, c constDef) V {
	if id, ok := m.constKey[key]; ok {
		return V{Kind: VConst, ID: id}
	}
	id := uint32(len(m.consts))
	m.consts = append(m.consts, c)
	m.constKey[key] = id
	return V{Kind: VConst, ID: id}
}

func (m *Module) Bool(v bool) V {
	var iv int64
	if v {
		iv = 1
	}
	return m.IntConst(m.Int(1), iv)
}
func (m *Module) I8(v uint8) V   { return m.IntConst(m.Int(8), int64(int8(v))) }
func (m *Module) I32(v uint32) V { return m.IntConst(m.Int(32), int64(int32(v))) }
func (m *Module) IntConst(ty Ty, v int64) V {
	return m.internConst(fmt.Sprintf("ci:%d:%d", ty, v), constDef{ty: ty, kind: constInt, ival: v})
}
func (m *Module) F32(v float32) V {
	bits := math.Float32bits(v)
	return m.internConst(fmt.Sprintf("cf:%d", bits), constDef{ty: m.Float(), kind: constFloat, fbits: bits})
}
func (m *Module) Undef(ty Ty) V {
	return m.internConst(fmt.Sprintf("cu:%d", ty), constDef{ty: ty, kind: constUndef})
}
func (m *Module) Aggregate(ty Ty, elems []V) V {
	ids := make([]uint32, len(elems))
	for i, e := range elems {
		ids[i] = e.ID
	}
	return m.internConst(fmt.Sprintf("ca:%d:%v", ty, ids), constDef{ty: ty, kind: constAggregate, elems: ids})
}

func (m *Module) NewBlock() int {
	id := len(m.blocks)
	m.blocks = append(m.blocks, blockDef{})
	return id
}

func (m *Module) Terminate(b int, t Term) {
	if t.Kind == TermCondBr && t.True == t.False {
		t = Term{Kind: TermBr, True: t.True}
	}
	m.blocks[b].term = t
}

func (m *Module) pushInst(b int, inst instDef) V {
	id := uint32(len(m.insts))
	m.insts = append(m.insts, inst)
	if inst.kind == opPhi {
		m.blocks[b].phis = append(m.blocks[b].phis, id)
	} else {
		m.blocks[b].body = append(m.blocks[b].body, id)
	}
	return V{Kind: VInst, ID: id}
}

func (m *Module) Bin(b int, op Bin, a, rhs V) V {
	return m.pushInst(b, instDef{ty: m.ValueType(a), kind: opBin, bin: op, a: a, b: rhs})
}
func (m *Module) Cast(b int, op Cast, v V, dst Ty) V {
	return m.pushInst(b, instDef{ty: dst, kind: opCast, castOp: op, a: v})
}
func (m *Module) Cmp(b int, pred uint8, a, rhs V) V {
	return m.pushInst(b, instDef{ty: m.Int(1), kind: opCmp, pred: pred, a: a, b: rhs})
}
func (m *Module) Select(b int, cond, tVal, fVal V) V {
	return m.pushInst(b, instDef{ty: m.ValueType(tVal), kind: opSelect, a: cond, b: tVal, c: fVal})
}
func (m *Module) Extract(b int, agg V, idx uint32) V {
	aggTy := m.ValueType(agg)
	elemTy := m.types[aggTy].fields[idx]
	return m.pushInst(b, instDef{ty: elemTy, kind: opExtract, a: agg, extract: idx})
}
func (m *Module) Call(b int, fn V, args []V) V {
	retTy := m.funcs[fn.ID].ret
	cp := append([]V(nil), args...)
	return m.pushInst(b, instDef{ty: retTy, kind: opCall, funcID: fn.ID, args: cp})
}
func (m *Module) Phi(b int, ty Ty) V {
	return m.pushInst(b, instDef{ty: ty, kind: opPhi})
}
func (m *Module) SetPhi(phi V, incoming []PhiIncoming) {
	m.insts[phi.ID].incoming = append([]PhiIncoming(nil), incoming...)
}

// Global déclare une variable globale (ex: mémoire partagée LDS en address space 3).
func (m *Module) Global(name string, ty Ty, space uint32) V {
	id := uint32(len(m.globals))
	ptrTy := m.Ptr(ty, space)
	m.globals = append(m.globals, globalVar{name: name, ty: ty, ptr: ptrTy, space: space})
	return V{Kind: VGlobal, ID: id}
}

func (m *Module) Gep(b int, pointeeTy Ty, ptr V, indices ...V) V {
	// Type résultat : pointeur vers l'élément final (si pointeeTy est un Array, vers son élément)
	resElem := pointeeTy
	if len(indices) >= 2 && m.types[pointeeTy].kind == tyArray {
		resElem = m.types[pointeeTy].point
	}
	space := m.types[m.ValueType(ptr)].space
	return m.pushInst(b, instDef{ty: m.Ptr(resElem, space), kind: opGep, gepTy: pointeeTy, a: ptr, args: append([]V(nil), indices...)})
}

func (m *Module) Load(b int, ptr V) V {
	elemTy := m.types[m.ValueType(ptr)].point
	return m.pushInst(b, instDef{ty: elemTy, kind: opLoad, a: ptr})
}

func (m *Module) Store(b int, ptr, val V) {
	m.pushInst(b, instDef{ty: m.Void(), kind: opStore, a: ptr, b: val})
}

func (m *Module) AtomicRmw(b int, op Rmw, ptr, val V) V {
	return m.pushInst(b, instDef{ty: m.ValueType(val), kind: opAtomicRmw, rmw: op, a: ptr, b: val})
}

func (m *Module) MDStr(s string) Md {
	if id, ok := m.strMDKey[s]; ok {
		return id
	}
	id := Md(len(m.mds))
	m.mds = append(m.mds, mdDef{kind: mdStr, str: s})
	m.strMDKey[s] = id
	return id
}
func (m *Module) MDValue(v V) Md {
	id := Md(len(m.mds))
	m.mds = append(m.mds, mdDef{kind: mdValue, ty: m.ValueType(v), val: v})
	return id
}
func (m *Module) MDNode(ops []*Md) Md {
	id := Md(len(m.mds))
	cp := append([]*Md(nil), ops...)
	m.mds = append(m.mds, mdDef{kind: mdNode, ops: cp})
	return id
}
func (m *Module) NamedMD(name string, nodes []Md) {
	cp := append([]Md(nil), nodes...)
	m.named = append(m.named, namedMD{name: name, nodes: cp})
}

func MDRef(m Md) *Md { return &m }

// Write sérialise le module en bitcode LLVM 3.7 non abrégé compatible DXIL.
func (m *Module) Write() []byte {
	const (
		moduleBlock        = 8
		paramAttrBlock     = 9
		paramAttrGrpBlock  = 10
		constantsBlock     = 11
		functionBlock      = 12
		valueSymtabBlock   = 14
		metadataBlock      = 15
		typeBlock          = 17
	)

	// Tous les blocs atteignables dans l'ordre RPO depuis le bloc 0
	visited := make([]bool, len(m.blocks))
	var post []int
	var dfs func(int)
	dfs = func(b int) {
		if b < 0 || b >= len(m.blocks) || visited[b] {
			return
		}
		visited[b] = true
		switch m.blocks[b].term.Kind {
		case TermBr:
			dfs(m.blocks[b].term.True)
		case TermCondBr:
			dfs(m.blocks[b].term.False)
			dfs(m.blocks[b].term.True)
		}
		post = append(post, b)
	}
	if len(m.blocks) > 0 {
		dfs(0)
	}
	layout := make([]int, len(post))
	for i := range post {
		layout[i] = post[len(post)-1-i]
	}
	blockPos := make([]uint64, len(m.blocks))
	for i, b := range layout {
		blockPos[b] = uint64(i)
	}

	var w bitWriter
	w.bytes([]byte{'B', 'C', 0xC0, 0xDE})
	w.enter(moduleBlock, 3)
	w.record(1, []uint64{1}) // VERSION = 1 (relative IDs)

	// PARAMATTR_GROUP_BLOCK & PARAMATTR_BLOCK
	w.enter(paramAttrGrpBlock, 3)
	groups := []struct {
		id    uint64
		kinds []uint64
	}{
		{1, []uint64{18, 20}}, // nounwind readnone
		{2, []uint64{18}},     // nounwind
		{3, []uint64{18, 21}}, // nounwind readonly
		{4, []uint64{12, 18}}, // noduplicate nounwind
	}
	for _, g := range groups {
		rec := []uint64{g.id, 0xFFFFFFFF}
		for _, k := range g.kinds {
			rec = append(rec, 0, k)
		}
		w.record(3, rec)
	}
	w.exit()
	w.enter(paramAttrBlock, 3)
	for id := uint64(1); id <= 4; id++ {
		w.record(2, []uint64{id})
	}
	w.exit()

	// TYPE_BLOCK
	w.enter(typeBlock, 4)
	w.record(1, []uint64{uint64(len(m.types))})
	for _, t := range m.types {
		switch t.kind {
		case tyVoid:
			w.record(2, nil)
		case tyFloat:
			w.record(3, nil)
		case tyInt:
			w.record(7, []uint64{uint64(t.bits)})
		case tyPtr:
			w.record(8, []uint64{uint64(t.point), uint64(t.space)})
		case tyArray:
			w.record(11, []uint64{uint64(t.length), uint64(t.point)})
		case tyStruct:
			rec := make([]uint64, 1+len(t.fields))
			rec[0] = 0 // non-packed
			for i, f := range t.fields {
				rec[1+i] = uint64(f)
			}
			if t.name != "" {
				w.record(19, strOps(t.name))
				w.record(20, rec)
			} else {
				w.record(18, rec)
			}
		case tyFunc:
			rec := make([]uint64, 2+len(t.fields))
			rec[0] = 0 // not vararg
			rec[1] = uint64(t.point)
			for i, p := range t.fields {
				rec[2+i] = uint64(p)
			}
			w.record(21, rec)
		}
	}
	w.exit()

	// Triple & DataLayout DXIL
	w.record(2, strOps("dxil-ms-dx"))
	w.record(3, strOps("e-m:e-p:32:32-i1:32-i8:32-i16:32-i32:32-i64:64-f16:32-f32:32-f64:64-n8:16:32:64"))

	// Globales et Fonctions
	gCount := uint32(len(m.globals))
	fCount := uint32(len(m.funcs))
	firstConst := uint64(gCount + fCount)
	for _, g := range m.globals {
		var constant, initVal, linkage uint64
		if g.hasInit {
			constant = 1
			initVal = firstConst + uint64(g.initID) + 1
			linkage = 3
		}
		w.record(7, []uint64{uint64(g.ty), (uint64(g.space) << 2) | 2 | constant, initVal, linkage, 3, 0})
	}
	for _, f := range m.funcs {
		var isProto uint64 = 1
		if f.body {
			isProto = 0
		}
		w.record(8, []uint64{uint64(f.ty), 0, isProto, 0, uint64(f.attr), 0, 0, 0, 0, 0, 0, 0, 0, 0})
	}

	// CONSTANTS_BLOCK
	w.enter(constantsBlock, 4)
	hasCurTy := false
	var curTy Ty
	for _, c := range m.consts {
		if !hasCurTy || curTy != c.ty {
			w.record(1, []uint64{uint64(c.ty)})
			curTy = c.ty
			hasCurTy = true
		}
		switch c.kind {
		case constUndef:
			w.record(3, nil)
		case constInt:
			w.record(4, []uint64{signedVBR(c.ival)})
		case constFloat:
			w.record(6, []uint64{uint64(c.fbits)})
		case constAggregate:
			rec := make([]uint64, len(c.elems))
			for i, eid := range c.elems {
				rec[i] = firstConst + uint64(eid)
			}
			w.record(7, rec)
		}
	}
	w.exit()

	// Élimination du code mort (DCE) par liste de travail : ne conserve que les instructions
	// ayant un effet de bord (Store, Atomic, Call non ReadNone/ReadOnly, CondBr) et leurs dépendances.
	live := make([]bool, len(m.insts))
	work := make([]uint32, 0, len(m.insts)/4+16)
	markLive := func(id uint32) {
		if !live[id] {
			live[id] = true
			work = append(work, id)
		}
	}
	isRooted := func(id uint32) bool {
		inst := &m.insts[id]
		switch inst.kind {
		case opStore, opAtomicRmw, opCmpXchg:
			return true
		case opCall:
			a := m.funcs[inst.funcID].attr
			return a != AttrReadNone && a != AttrReadOnly
		default:
			return false
		}
	}
	for _, bIdx := range layout {
		blk := &m.blocks[bIdx]
		for _, id := range blk.body {
			if isRooted(id) {
				markLive(id)
			}
		}
		if blk.term.Kind == TermCondBr && blk.term.Cond.Kind == VInst {
			markLive(blk.term.Cond.ID)
		}
	}
	for len(work) > 0 {
		id := work[len(work)-1]
		work = work[:len(work)-1]
		inst := &m.insts[id]
		markVal := func(v V) {
			if v.Kind == VInst {
				markLive(v.ID)
			}
		}
		switch inst.kind {
		case opBin, opCmp, opStore, opAtomicRmw:
			markVal(inst.a)
			markVal(inst.b)
		case opCast, opExtract, opLoad:
			markVal(inst.a)
		case opSelect, opCmpXchg:
			markVal(inst.a)
			markVal(inst.b)
			markVal(inst.c)
		case opCall:
			for _, a := range inst.args {
				markVal(a)
			}
		case opGep:
			markVal(inst.a)
			for _, a := range inst.args {
				markVal(a)
			}
		case opPhi:
			for _, inc := range inst.incoming {
				if inc.Block >= 0 && inc.Block < len(visited) && visited[inc.Block] {
					markVal(inc.Val)
				}
			}
		}
	}

	// Attribution des IDs absolus aux instructions vivantes en ordre de layout
	baseID := gCount + fCount + uint32(len(m.consts))
	instIDs := make([]uint32, len(m.insts))
	for i := range instIDs {
		instIDs[i] = 0xFFFFFFFF
	}
	nextID := baseID
	for _, bIdx := range layout {
		blk := &m.blocks[bIdx]
		for _, id := range blk.phis {
			if live[id] && !m.isVoid(m.insts[id].ty) {
				instIDs[id] = nextID
				nextID++
			}
		}
		for _, id := range blk.body {
			if live[id] && !m.isVoid(m.insts[id].ty) {
				instIDs[id] = nextID
				nextID++
			}
		}
	}
	absID := func(v V) uint32 {
		switch v.Kind {
		case VGlobal:
			return v.ID
		case VFunc:
			return gCount + v.ID
		case VConst:
			return gCount + fCount + v.ID
		case VInst:
			return instIDs[v.ID]
		default:
			return 0
		}
	}

	// METADATA_BLOCK (nœuds + nommés)
	w.enter(metadataBlock, 3)
	for _, md := range m.mds {
		switch md.kind {
		case mdStr:
			w.record(1, strOps(md.str))
		case mdValue:
			w.record(2, []uint64{uint64(md.ty), uint64(absID(md.val))})
		case mdNode:
			rec := make([]uint64, len(md.ops))
			for i, op := range md.ops {
				if op != nil {
					rec[i] = uint64(*op) + 1
				}
			}
			w.record(3, rec)
		}
	}
	for _, nm := range m.named {
		w.record(4, strOps(nm.name))
		rec := make([]uint64, len(nm.nodes))
		for i, n := range nm.nodes {
			rec[i] = uint64(n)
		}
		w.record(10, rec)
	}
	w.exit()

	// METADATA_BLOCK (kinds standards LLVM 3.7 requis par DXIL)
	w.enter(metadataBlock, 3)
	mdKinds := []string{
		"dbg", "tbaa", "prof", "fpmath", "range", "tbaa.struct",
		"invariant.load", "alias.scope", "noalias", "nontemporal",
		"llvm.mem.parallel_loop_access", "nonnull", "dereferenceable", "dereferenceable_or_null",
	}
	for i, k := range mdKinds {
		rec := append([]uint64{uint64(i)}, strOps(k)...)
		w.record(6, rec)
	}
	w.exit()

	// VALUE_SYMTAB_BLOCK
	w.enter(valueSymtabBlock, 4)
	symIdx := uint64(0)
	for _, g := range m.globals {
		w.record(1, append([]uint64{symIdx}, strOps(g.name)...))
		symIdx++
	}
	for _, f := range m.funcs {
		w.record(1, append([]uint64{symIdx}, strOps(f.name)...))
		symIdx++
	}
	w.exit()

	// FUNCTION_BLOCK (corps de main)
	w.enter(functionBlock, 4)
	w.record(1, []uint64{uint64(len(layout))})
	curInstID := baseID
	emitInst := func(id uint32) {
		inst := &m.insts[id]
		rel := func(v V) uint64 {
			return uint64(curInstID - absID(v))
		}
		switch inst.kind {
		case opBin:
			w.record(2, []uint64{rel(inst.a), rel(inst.b), uint64(inst.bin)})
		case opCast:
			w.record(3, []uint64{rel(inst.a), uint64(inst.ty), uint64(inst.castOp)})
		case opCmp:
			w.record(28, []uint64{rel(inst.a), rel(inst.b), uint64(inst.pred)})
		case opSelect:
			w.record(29, []uint64{rel(inst.b), rel(inst.c), rel(inst.a)})
		case opExtract:
			w.record(26, []uint64{rel(inst.a), uint64(inst.extract)})
		case opCall:
			rec := make([]uint64, 0, 4+len(inst.args))
			rec = append(rec, 0, 1<<15, uint64(m.funcs[inst.funcID].ty), rel(V{Kind: VFunc, ID: inst.funcID}))
			for _, a := range inst.args {
				rec = append(rec, rel(a))
			}
			w.record(34, rec)
		case opPhi:
			rec := make([]uint64, 0, 1+2*len(inst.incoming))
			rec = append(rec, uint64(inst.ty))
			for _, inc := range inst.incoming {
				if inc.Block >= 0 && inc.Block < len(visited) && visited[inc.Block] {
					rec = append(rec, signedVBR(int64(curInstID)-int64(absID(inc.Val))), blockPos[inc.Block])
				}
			}
			w.record(16, rec)
		case opGep:
			rec := make([]uint64, 0, 3+len(inst.args))
			rec = append(rec, 0, uint64(inst.gepTy), rel(inst.a))
			for _, a := range inst.args {
				rec = append(rec, rel(a))
			}
			w.record(43, rec)
		case opLoad:
			w.record(20, []uint64{rel(inst.a), uint64(inst.ty), 3, 0})
		case opStore:
			w.record(44, []uint64{rel(inst.a), rel(inst.b), 3, 0})
		case opAtomicRmw:
			w.record(38, []uint64{rel(inst.a), rel(inst.b), uint64(inst.rmw), 0, 6, 1})
		case opCmpXchg:
			w.record(46, []uint64{rel(inst.a), rel(inst.b), rel(inst.c), 0, 6, 1, 6, 0})
		}
		if !m.isVoid(inst.ty) {
			curInstID++
		}
	}
	for _, bIdx := range layout {
		blk := &m.blocks[bIdx]
		for _, id := range blk.phis {
			if live[id] {
				emitInst(id)
			}
		}
		for _, id := range blk.body {
			if live[id] {
				emitInst(id)
			}
		}
		switch blk.term.Kind {
		case TermRet:
			w.record(10, nil)
		case TermBr:
			w.record(11, []uint64{blockPos[blk.term.True]})
		case TermCondBr:
			w.record(11, []uint64{blockPos[blk.term.True], blockPos[blk.term.False], uint64(curInstID - absID(blk.term.Cond))})
		}
	}
	w.exit()
	w.exit()
	return w.finish()
}

func strOps(s string) []uint64 {
	out := make([]uint64, len(s))
	for i := 0; i < len(s); i++ {
		out[i] = uint64(s[i])
	}
	return out
}

func signedVBR(v int64) uint64 {
	if v >= 0 {
		return uint64(v) << 1
	}
	return (uint64(-v) << 1) | 1
}

type blockFrame struct {
	width uint32
	start int
}

type bitWriter struct {
	words []uint32
	cur   uint64
	bits  uint32
	stack []blockFrame
}

func (w *bitWriter) width() uint32 {
	if len(w.stack) == 0 {
		return 2
	}
	return w.stack[len(w.stack)-1].width
}

func (w *bitWriter) emit(v uint64, width uint32) {
	w.cur |= v << w.bits
	w.bits += width
	for w.bits >= 32 {
		w.words = append(w.words, uint32(w.cur))
		w.cur >>= 32
		w.bits -= 32
	}
}

func (w *bitWriter) vbr(v uint64, width uint32) {
	hi := uint64(1) << (width - 1)
	for v >= hi {
		w.emit((v&(hi-1))|hi, width)
		v >>= (width - 1)
	}
	w.emit(v, width)
}

func (w *bitWriter) align() {
	if w.bits > 0 {
		w.words = append(w.words, uint32(w.cur))
		w.cur = 0
		w.bits = 0
	}
}

func (w *bitWriter) bytes(b []byte) {
	for _, x := range b {
		w.emit(uint64(x), 8)
	}
}

func (w *bitWriter) enter(id uint64, width uint32) {
	w.emit(1, w.width()) // ENTER_SUBBLOCK
	w.vbr(id, 8)
	w.vbr(uint64(width), 4)
	w.align()
	w.words = append(w.words, 0)
	w.stack = append(w.stack, blockFrame{width: width, start: len(w.words)})
}

func (w *bitWriter) exit() {
	w.emit(0, w.width()) // END_BLOCK
	w.align()
	top := w.stack[len(w.stack)-1]
	w.stack = w.stack[:len(w.stack)-1]
	w.words[top.start-1] = uint32(len(w.words) - top.start)
}

func (w *bitWriter) record(code uint64, ops []uint64) {
	w.emit(3, w.width()) // UNABBREV_RECORD
	w.vbr(code, 6)
	w.vbr(uint64(len(ops)), 6)
	for _, o := range ops {
		w.vbr(o, 6)
	}
}

func (w *bitWriter) finish() []byte {
	w.align()
	out := make([]byte, len(w.words)*4)
	for i, wd := range w.words {
		binary.LittleEndian.PutUint32(out[4*i:4*i+4], wd)
	}
	return out
}
