package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	classMagic    = 0xCAFEBABE
	accPublic     = 0x0001
	accPrivate    = 0x0002
	accStatic     = 0x0008
	accBridge     = 0x0040
	accInterface  = 0x0200
	accAbstract   = 0x0400
	accSynthetic  = 0x1000
	accAnnotation = 0x2000
	accModule     = 0x8000
)

type MainCandidate struct {
	ClassName  string `json:"class_name"`
	SimpleName string `json:"simple_name"`
	Rank       int    `json:"rank"`
	Nested     bool   `json:"nested"`
}

type TestMethod struct {
	ClassName   string `json:"class_name"`
	SimpleName  string `json:"simple_name"`
	PackageName string `json:"package_name"`
	MethodName  string `json:"method_name"`
	IsStatic    bool   `json:"is_static"`
}

type parsedTestMethod struct {
	Name     string
	IsStatic bool
}

type classInfo struct {
	BinaryName            string
	MajorVersion          uint16
	MainRank              int
	UsesReflection        bool
	IsConcreteClass       bool
	HasAccessibleNoArgCtr bool
	TestMethods           []parsedTestMethod
}

type byteReader struct {
	data []byte
	pos  int
}

func (r *byteReader) u1() (byte, error) {
	if r.pos+1 > len(r.data) {
		return 0, errors.New("unexpected end of class file")
	}
	v := r.data[r.pos]
	r.pos++
	return v, nil
}

func (r *byteReader) u2() (uint16, error) {
	if r.pos+2 > len(r.data) {
		return 0, errors.New("unexpected end of class file")
	}
	v := binary.BigEndian.Uint16(r.data[r.pos : r.pos+2])
	r.pos += 2
	return v, nil
}

func (r *byteReader) u4() (uint32, error) {
	if r.pos+4 > len(r.data) {
		return 0, errors.New("unexpected end of class file")
	}
	v := binary.BigEndian.Uint32(r.data[r.pos : r.pos+4])
	r.pos += 4
	return v, nil
}

func (r *byteReader) skip(n int) error {
	if n < 0 || r.pos+n > len(r.data) {
		return errors.New("unexpected end of class file")
	}
	r.pos += n
	return nil
}

func (r *byteReader) bytes(n int) ([]byte, error) {
	if n < 0 || r.pos+n > len(r.data) {
		return nil, errors.New("unexpected end of class file")
	}
	out := r.data[r.pos : r.pos+n]
	r.pos += n
	return out, nil
}

type classABIInfo struct {
	BinaryName     string
	SourceFile     string
	ABIHash        string
	AnnotationHash string
	Refs           []string
}

type constPool struct {
	utf8       []string
	classIdx   []uint16
	stringIdx  []uint16
	consts     []string
	ntDescIdx  []uint16
}

func (cp *constPool) utf8At(idx uint16) string {
	if int(idx) < len(cp.utf8) {
		return cp.utf8[idx]
	}
	return ""
}

func (cp *constPool) className(idx uint16) string {
	if int(idx) >= len(cp.classIdx) {
		return ""
	}
	return strings.ReplaceAll(cp.utf8At(cp.classIdx[idx]), "/", ".")
}

func (cp *constPool) constValue(idx uint16) string {
	if int(idx) < len(cp.consts) && cp.consts[idx] != "" {
		return cp.consts[idx]
	}
	if int(idx) < len(cp.stringIdx) && cp.stringIdx[idx] != 0 {
		return "S:" + cp.utf8At(cp.stringIdx[idx])
	}
	if int(idx) < len(cp.utf8) && cp.utf8[idx] != "" {
		return "U:" + cp.utf8[idx]
	}
	return ""
}

func parseClassABI(data []byte) (classABIInfo, error) {
	r := byteReader{data: data}

	magic, err := r.u4()
	if err != nil {
		return classABIInfo{}, err
	}
	if magic != classMagic {
		return classABIInfo{}, fmt.Errorf("invalid class file magic: 0x%08x", magic)
	}
	if err := r.skip(4); err != nil { // minor, major
		return classABIInfo{}, err
	}

	cpCount, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	if cpCount == 0 {
		return classABIInfo{}, errors.New("invalid constant pool count 0")
	}

	cp := constPool{
		utf8:      make([]string, cpCount),
		classIdx:  make([]uint16, cpCount),
		stringIdx: make([]uint16, cpCount),
		consts:    make([]string, cpCount),
	}

	for i := 1; i < int(cpCount); i++ {
		tag, err := r.u1()
		if err != nil {
			return classABIInfo{}, err
		}
		switch tag {
		case 1: // CONSTANT_Utf8
			n, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			raw, err := r.bytes(int(n))
			if err != nil {
				return classABIInfo{}, err
			}
			cp.utf8[i] = string(raw)
		case 3: // CONSTANT_Integer
			v, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.consts[i] = "I:" + strconv.FormatInt(int64(int32(v)), 10)
		case 4: // CONSTANT_Float
			v, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.consts[i] = fmt.Sprintf("F:%08x", v)
		case 5: // CONSTANT_Long
			hi, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			lo, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			val := (int64(hi) << 32) | int64(lo)
			cp.consts[i] = "J:" + strconv.FormatInt(val, 10)
			i++
		case 6: // CONSTANT_Double
			hi, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			lo, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.consts[i] = fmt.Sprintf("D:%08x%08x", hi, lo)
			i++
		case 7: // CONSTANT_Class
			idx, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.classIdx[i] = idx
		case 8: // CONSTANT_String
			idx, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.stringIdx[i] = idx
		case 9, 10, 11, 17, 18:
			if err := r.skip(4); err != nil {
				return classABIInfo{}, err
			}
		case 12: // CONSTANT_NameAndType
			if err := r.skip(2); err != nil {
				return classABIInfo{}, err
			}
			descIdx, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			cp.ntDescIdx = append(cp.ntDescIdx, descIdx)
		case 15: // CONSTANT_MethodHandle
			if err := r.skip(3); err != nil {
				return classABIInfo{}, err
			}
		case 16, 19, 20:
			if err := r.skip(2); err != nil {
				return classABIInfo{}, err
			}
		default:
			return classABIInfo{}, fmt.Errorf("unknown constant pool tag %d at index %d", tag, i)
		}
	}

	refsSet := make(map[string]struct{})
	addClassRef := func(internal string) {
		for strings.HasPrefix(internal, "[") {
			internal = internal[1:]
		}
		if strings.HasPrefix(internal, "L") && strings.HasSuffix(internal, ";") {
			internal = internal[1 : len(internal)-1]
		}
		if internal == "" || len(internal) == 1 {
			return
		}
		refsSet[strings.ReplaceAll(internal, "/", ".")] = struct{}{}
	}
	for _, idx := range cp.classIdx {
		if idx != 0 {
			addClassRef(cp.utf8At(idx))
		}
	}
	for _, idx := range cp.ntDescIdx {
		extractDescriptorRefs(cp.utf8At(idx), refsSet)
	}

	classFlags, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	thisClass, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	binaryName := cp.className(thisClass)
	if binaryName == "" {
		return classABIInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}
	superClass, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	superName := ""
	if superClass != 0 {
		superName = cp.className(superClass)
	}

	ifacesCount, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	ifaces := make([]string, 0, ifacesCount)
	for i := 0; i < int(ifacesCount); i++ {
		idx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		ifaces = append(ifaces, cp.className(idx))
	}

	var allAnns []string

	// Fields.
	fieldsCount, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var fieldABIs []string
	for i := 0; i < int(fieldsCount); i++ {
		fFlags, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fNameIdx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fDescIdx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fName := cp.utf8At(fNameIdx)
		fDesc := cp.utf8At(fDescIdx)
		extractDescriptorRefs(fDesc, refsSet)

		var fSig, fConst string
		var fAnns []string
		attrCount, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		for a := 0; a < int(attrCount); a++ {
			aNameIdx, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			aLen, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			aBytes, err := r.bytes(int(aLen))
			if err != nil {
				return classABIInfo{}, err
			}
			aName := cp.utf8At(aNameIdx)
			switch aName {
			case "ConstantValue":
				if len(aBytes) == 2 {
					fConst = cp.constValue(binary.BigEndian.Uint16(aBytes))
				}
			case "Signature":
				if len(aBytes) == 2 {
					fSig = cp.utf8At(binary.BigEndian.Uint16(aBytes))
					extractDescriptorRefs(fSig, refsSet)
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				anns, err := decodeAnnotationsAttr(aBytes, &cp, refsSet)
				if err == nil {
					for _, ann := range anns {
						fAnns = append(fAnns, aName+":"+ann)
						allAnns = append(allAnns, "F:"+fName+":"+aName+":"+ann)
					}
				}
			}
		}

		if fFlags&accPrivate != 0 {
			continue
		}
		sort.Strings(fAnns)
		fieldABIs = append(fieldABIs, fmt.Sprintf("F:%d:%s:%s:%s:%s:%s", fFlags, fName, fDesc, fSig, fConst, strings.Join(fAnns, ",")))
	}

	// Methods.
	methodsCount, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var methodABIs []string
	for i := 0; i < int(methodsCount); i++ {
		mFlags, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		mNameIdx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		mDescIdx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		mName := cp.utf8At(mNameIdx)
		mDesc := cp.utf8At(mDescIdx)
		extractDescriptorRefs(mDesc, refsSet)

		var mSig, mAnnDefault string
		var mExcs, mParams, mAnns []string
		attrCount, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		for a := 0; a < int(attrCount); a++ {
			aNameIdx, err := r.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			aLen, err := r.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			aBytes, err := r.bytes(int(aLen))
			if err != nil {
				return classABIInfo{}, err
			}
			aName := cp.utf8At(aNameIdx)
			switch aName {
			case "Signature":
				if len(aBytes) == 2 {
					mSig = cp.utf8At(binary.BigEndian.Uint16(aBytes))
					extractDescriptorRefs(mSig, refsSet)
				}
			case "Exceptions":
				ar := byteReader{data: aBytes}
				if ec, err := ar.u2(); err == nil {
					for e := 0; e < int(ec); e++ {
						if idx, err := ar.u2(); err == nil {
							cn := cp.className(idx)
							mExcs = append(mExcs, cn)
							refsSet[cn] = struct{}{}
						}
					}
				}
			case "MethodParameters":
				ar := byteReader{data: aBytes}
				if pc, err := ar.u1(); err == nil {
					for p := 0; p < int(pc); p++ {
						pnIdx, err1 := ar.u2()
						pf, err2 := ar.u2()
						if err1 != nil || err2 != nil {
							break
						}
						mParams = append(mParams, fmt.Sprintf("%s#%d", cp.utf8At(pnIdx), pf))
					}
				}
			case "AnnotationDefault":
				ar := byteReader{data: aBytes}
				if v, err := decodeElementValue(&ar, &cp, refsSet); err == nil {
					mAnnDefault = v
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				anns, err := decodeAnnotationsAttr(aBytes, &cp, refsSet)
				if err == nil {
					for _, ann := range anns {
						mAnns = append(mAnns, aName+":"+ann)
						allAnns = append(allAnns, "M:"+mName+mDesc+":"+aName+":"+ann)
					}
				}
			case "RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations":
				ar := byteReader{data: aBytes}
				if np, err := ar.u1(); err == nil {
					for p := 0; p < int(np); p++ {
						if na, err := ar.u2(); err == nil {
							for k := 0; k < int(na); k++ {
								if ann, err := decodeAnnotation(&ar, &cp, refsSet); err == nil {
									entry := fmt.Sprintf("%s[%d]:%s", aName, p, ann)
									mAnns = append(mAnns, entry)
									allAnns = append(allAnns, "M:"+mName+mDesc+":"+entry)
								}
							}
						}
					}
				}
			}
		}

		if mFlags&accPrivate != 0 || mName == "<clinit>" {
			continue
		}
		sort.Strings(mExcs)
		sort.Strings(mAnns)
		methodABIs = append(methodABIs, fmt.Sprintf("M:%d:%s:%s:%s:%s:%s:%s:%s",
			mFlags, mName, mDesc, mSig,
			strings.Join(mExcs, ","),
			strings.Join(mParams, ","),
			mAnnDefault,
			strings.Join(mAnns, ","),
		))
	}

	// Class attributes.
	var sourceFile, classSig string
	var classAnns, innerClasses, permitted, recordComps []string
	classAttrCount, err := r.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	for a := 0; a < int(classAttrCount); a++ {
		aNameIdx, err := r.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		aLen, err := r.u4()
		if err != nil {
			return classABIInfo{}, err
		}
		aBytes, err := r.bytes(int(aLen))
		if err != nil {
			return classABIInfo{}, err
		}
		aName := cp.utf8At(aNameIdx)
		switch aName {
		case "SourceFile":
			if len(aBytes) == 2 {
				sourceFile = cp.utf8At(binary.BigEndian.Uint16(aBytes))
			}
		case "Signature":
			if len(aBytes) == 2 {
				classSig = cp.utf8At(binary.BigEndian.Uint16(aBytes))
				extractDescriptorRefs(classSig, refsSet)
			}
		case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
			anns, err := decodeAnnotationsAttr(aBytes, &cp, refsSet)
			if err == nil {
				for _, ann := range anns {
					classAnns = append(classAnns, aName+":"+ann)
					allAnns = append(allAnns, "C:"+aName+":"+ann)
				}
			}
		case "InnerClasses":
			ar := byteReader{data: aBytes}
			if nc, err := ar.u2(); err == nil {
				for k := 0; k < int(nc); k++ {
					innerIdx, err1 := ar.u2()
					outerIdx, err2 := ar.u2()
					nameIdx, err3 := ar.u2()
					flags, err4 := ar.u2()
					if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
						break
					}
					// Include only named, non-private inner classes declared on or equal to this class.
					if nameIdx == 0 || flags&accPrivate != 0 {
						continue
					}
					innerName := cp.className(innerIdx)
					outerName := ""
					if outerIdx != 0 {
						outerName = cp.className(outerIdx)
					}
					if innerName == binaryName || outerName == binaryName {
						innerClasses = append(innerClasses, fmt.Sprintf("%s:%s:%s:%d", innerName, outerName, cp.utf8At(nameIdx), flags))
					}
				}
			}
		case "PermittedSubclasses":
			ar := byteReader{data: aBytes}
			if nc, err := ar.u2(); err == nil {
				for k := 0; k < int(nc); k++ {
					if idx, err := ar.u2(); err == nil {
						cn := cp.className(idx)
						permitted = append(permitted, cn)
						refsSet[cn] = struct{}{}
					}
				}
			}
		case "Record":
			ar := byteReader{data: aBytes}
			if nc, err := ar.u2(); err == nil {
				for k := 0; k < int(nc); k++ {
					rcNameIdx, err1 := ar.u2()
					rcDescIdx, err2 := ar.u2()
					rcAttrCount, err3 := ar.u2()
					if err1 != nil || err2 != nil || err3 != nil {
						break
					}
					rcName := cp.utf8At(rcNameIdx)
					rcDesc := cp.utf8At(rcDescIdx)
					extractDescriptorRefs(rcDesc, refsSet)
					var rcSig string
					var rcAnns []string
					for ca := 0; ca < int(rcAttrCount); ca++ {
						caNameIdx, err1 := ar.u2()
						caLen, err2 := ar.u4()
						if err1 != nil || err2 != nil {
							break
						}
						caBytes, err := ar.bytes(int(caLen))
						if err != nil {
							break
						}
						caName := cp.utf8At(caNameIdx)
						switch caName {
						case "Signature":
							if len(caBytes) == 2 {
								rcSig = cp.utf8At(binary.BigEndian.Uint16(caBytes))
								extractDescriptorRefs(rcSig, refsSet)
							}
						case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
							if anns, err := decodeAnnotationsAttr(caBytes, &cp, refsSet); err == nil {
								for _, ann := range anns {
									rcAnns = append(rcAnns, caName+":"+ann)
									allAnns = append(allAnns, "R:"+rcName+":"+caName+":"+ann)
								}
							}
						}
					}
					sort.Strings(rcAnns)
					recordComps = append(recordComps, fmt.Sprintf("%s:%s:%s:%s", rcName, rcDesc, rcSig, strings.Join(rcAnns, ",")))
				}
			}
		}
	}

	sort.Strings(fieldABIs)
	sort.Strings(methodABIs)
	sort.Strings(classAnns)
	sort.Strings(innerClasses)
	sort.Strings(permitted)
	sort.Strings(allAnns)

	abiHasher := sha256.New()
	writePart := func(s string) {
		abiHasher.Write([]byte(strconv.Itoa(len(s))))
		abiHasher.Write([]byte{':'})
		abiHasher.Write([]byte(s))
		abiHasher.Write([]byte{0})
	}
	writePart(fmt.Sprintf("C:%d:%s:%s", classFlags, binaryName, superName))
	writePart(strings.Join(ifaces, ","))
	writePart(classSig)
	writePart(strings.Join(classAnns, ";"))
	writePart(strings.Join(innerClasses, ";"))
	writePart(strings.Join(permitted, ","))
	writePart(strings.Join(recordComps, ";"))
	for _, f := range fieldABIs {
		writePart(f)
	}
	for _, m := range methodABIs {
		writePart(m)
	}

	annHasher := sha256.New()
	for _, a := range allAnns {
		annHasher.Write([]byte(a))
		annHasher.Write([]byte{0})
	}

	delete(refsSet, binaryName)
	refs := make([]string, 0, len(refsSet))
	for ref := range refsSet {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	return classABIInfo{
		BinaryName:     binaryName,
		SourceFile:     sourceFile,
		ABIHash:        hex.EncodeToString(abiHasher.Sum(nil)[:16]),
		AnnotationHash: hex.EncodeToString(annHasher.Sum(nil)[:16]),
		Refs:           refs,
	}, nil
}

func decodeAnnotationsAttr(data []byte, cp *constPool, refs map[string]struct{}) ([]string, error) {
	r := byteReader{data: data}
	count, err := r.u2()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, count)
	for i := 0; i < int(count); i++ {
		ann, err := decodeAnnotation(&r, cp, refs)
		if err != nil {
			return nil, err
		}
		out = append(out, ann)
	}
	sort.Strings(out)
	return out, nil
}

func decodeAnnotation(r *byteReader, cp *constPool, refs map[string]struct{}) (string, error) {
	typeIdx, err := r.u2()
	if err != nil {
		return "", err
	}
	typeDesc := cp.utf8At(typeIdx)
	extractDescriptorRefs(typeDesc, refs)
	numPairs, err := r.u2()
	if err != nil {
		return "", err
	}
	pairs := make([]string, 0, numPairs)
	for i := 0; i < int(numPairs); i++ {
		nameIdx, err := r.u2()
		if err != nil {
			return "", err
		}
		val, err := decodeElementValue(r, cp, refs)
		if err != nil {
			return "", err
		}
		pairs = append(pairs, cp.utf8At(nameIdx)+"="+val)
	}
	sort.Strings(pairs)
	return "@" + typeDesc + "(" + strings.Join(pairs, ",") + ")", nil
}

func decodeElementValue(r *byteReader, cp *constPool, refs map[string]struct{}) (string, error) {
	tag, err := r.u1()
	if err != nil {
		return "", err
	}
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
		idx, err := r.u2()
		if err != nil {
			return "", err
		}
		return string(tag) + ":" + cp.constValue(idx), nil
	case 'e':
		typeIdx, err := r.u2()
		if err != nil {
			return "", err
		}
		constIdx, err := r.u2()
		if err != nil {
			return "", err
		}
		td := cp.utf8At(typeIdx)
		extractDescriptorRefs(td, refs)
		return "e:" + td + "." + cp.utf8At(constIdx), nil
	case 'c':
		idx, err := r.u2()
		if err != nil {
			return "", err
		}
		cd := cp.utf8At(idx)
		extractDescriptorRefs(cd, refs)
		return "c:" + cd, nil
	case '@':
		return decodeAnnotation(r, cp, refs)
	case '[':
		n, err := r.u2()
		if err != nil {
			return "", err
		}
		vals := make([]string, 0, n)
		for i := 0; i < int(n); i++ {
			v, err := decodeElementValue(r, cp, refs)
			if err != nil {
				return "", err
			}
			vals = append(vals, v)
		}
		return "[" + strings.Join(vals, ",") + "]", nil
	default:
		return "", fmt.Errorf("unknown annotation element_value tag %q", tag)
	}
}

func extractDescriptorRefs(desc string, refs map[string]struct{}) {
	for i := 0; i < len(desc); i++ {
		if desc[i] != 'L' {
			continue
		}
		j := i + 1
		for j < len(desc) && desc[j] != ';' && desc[j] != '<' {
			j++
		}
		if j > i+1 && j < len(desc) {
			name := desc[i+1 : j]
			if strings.ContainsRune(name, '/') || !strings.ContainsAny(name, "()[") {
				refs[strings.ReplaceAll(name, "/", ".")] = struct{}{}
			}
		}
		i = j
	}
}

func parseClassFile(data []byte) (classInfo, error) {
	r := byteReader{data: data}

	magic, err := r.u4()
	if err != nil {
		return classInfo{}, err
	}
	if magic != classMagic {
		return classInfo{}, fmt.Errorf("invalid class file magic: 0x%08x", magic)
	}

	if err := r.skip(2); err != nil { // minor_version
		return classInfo{}, err
	}
	majorVersion, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}

	cpCount, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	if cpCount == 0 {
		return classInfo{}, errors.New("invalid constant pool count 0")
	}

	utf8Pool := make([]string, cpCount)
	classNameIndex := make([]uint16, cpCount)
	var nameAndTypeDescIdx []uint16

	for i := 1; i < int(cpCount); i++ {
		tag, err := r.u1()
		if err != nil {
			return classInfo{}, err
		}
		switch tag {
		case 1: // CONSTANT_Utf8
			n, err := r.u2()
			if err != nil {
				return classInfo{}, err
			}
			raw, err := r.bytes(int(n))
			if err != nil {
				return classInfo{}, err
			}
			utf8Pool[i] = string(raw)
		case 3, 4, 9, 10, 11, 17, 18:
			if err := r.skip(4); err != nil {
				return classInfo{}, err
			}
		case 12: // CONSTANT_NameAndType
			if err := r.skip(2); err != nil { // name_index
				return classInfo{}, err
			}
			descIdx, err := r.u2()
			if err != nil {
				return classInfo{}, err
			}
			nameAndTypeDescIdx = append(nameAndTypeDescIdx, descIdx)
		case 5, 6: // CONSTANT_Long, CONSTANT_Double take 2 entries
			if err := r.skip(8); err != nil {
				return classInfo{}, err
			}
			i++
		case 7: // CONSTANT_Class
			idx, err := r.u2()
			if err != nil {
				return classInfo{}, err
			}
			classNameIndex[i] = idx
		case 8, 16, 19, 20:
			if err := r.skip(2); err != nil {
				return classInfo{}, err
			}
		case 15: // CONSTANT_MethodHandle
			if err := r.skip(3); err != nil {
				return classInfo{}, err
			}
		default:
			return classInfo{}, fmt.Errorf("unknown constant pool tag %d at index %d", tag, i)
		}
	}

	usesReflection := false
	for _, idx := range classNameIndex {
		if idx > 0 && int(idx) < len(utf8Pool) && strings.HasPrefix(utf8Pool[idx], "java/lang/reflect/") {
			usesReflection = true
			break
		}
	}
	if !usesReflection {
		for _, idx := range nameAndTypeDescIdx {
			if idx > 0 && int(idx) < len(utf8Pool) && strings.Contains(utf8Pool[idx], "Ljava/lang/reflect/") {
				usesReflection = true
				break
			}
		}
	}

	classFlags, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	thisClass, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	if int(thisClass) >= len(classNameIndex) {
		return classInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}
	nameIdx := classNameIndex[thisClass]
	if int(nameIdx) >= len(utf8Pool) || utf8Pool[nameIdx] == "" {
		return classInfo{}, fmt.Errorf("invalid class name index %d", nameIdx)
	}
	binaryName := strings.ReplaceAll(utf8Pool[nameIdx], "/", ".")

	if err := r.skip(2); err != nil { // super_class
		return classInfo{}, err
	}
	ifacesCount, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	if err := r.skip(int(ifacesCount) * 2); err != nil {
		return classInfo{}, err
	}

	fieldsCount, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	for i := 0; i < int(fieldsCount); i++ {
		if err := r.skip(6); err != nil {
			return classInfo{}, err
		}
		if err := skipAttributes(&r); err != nil {
			return classInfo{}, err
		}
	}

	methodsCount, err := r.u2()
	if err != nil {
		return classInfo{}, err
	}
	isConcreteClass := classFlags&(accInterface|accAbstract|accAnnotation|accModule|accSynthetic) == 0
	canRunInstanceMain := classFlags&(accInterface|accAbstract|accAnnotation|accModule) == 0
	bestRank := 0
	hasAccessibleNoArgCtr := false
	var rawTestMethods []parsedTestMethod

	for i := 0; i < int(methodsCount); i++ {
		mFlags, err := r.u2()
		if err != nil {
			return classInfo{}, err
		}
		mNameIdx, err := r.u2()
		if err != nil {
			return classInfo{}, err
		}
		mDescIdx, err := r.u2()
		if err != nil {
			return classInfo{}, err
		}
		if err := skipAttributes(&r); err != nil {
			return classInfo{}, err
		}

		if int(mNameIdx) >= len(utf8Pool) || int(mDescIdx) >= len(utf8Pool) {
			continue
		}
		name := utf8Pool[mNameIdx]
		desc := utf8Pool[mDescIdx]

		if name == "<init>" && desc == "()V" && mFlags&(accPrivate|accSynthetic) == 0 {
			hasAccessibleNoArgCtr = true
			continue
		}

		if mFlags&(accPrivate|accAbstract|accSynthetic|accBridge) != 0 {
			continue
		}

		isStatic := mFlags&accStatic != 0
		isPublic := mFlags&accPublic != 0

		if name == "main" {
			rank := 0
			switch {
			case isPublic && isStatic && desc == "([Ljava/lang/String;)V":
				rank = 4
			case isStatic && desc == "([Ljava/lang/String;)V":
				rank = 3
			case isStatic && desc == "()V":
				rank = 2
			case !isStatic && canRunInstanceMain && (desc == "([Ljava/lang/String;)V" || desc == "()V"):
				rank = 1
			}
			if rank > bestRank {
				bestRank = rank
			}
		}

		if isConcreteClass && strings.HasPrefix(name, "test") && desc == "()V" {
			rawTestMethods = append(rawTestMethods, parsedTestMethod{
				Name:     name,
				IsStatic: isStatic,
			})
		}
	}

	var testMethods []parsedTestMethod
	if isConcreteClass && len(rawTestMethods) > 0 {
		for _, tm := range rawTestMethods {
			if tm.IsStatic || hasAccessibleNoArgCtr {
				testMethods = append(testMethods, tm)
			}
		}
	}

	return classInfo{
		BinaryName:            binaryName,
		MajorVersion:          majorVersion,
		MainRank:              bestRank,
		UsesReflection:        usesReflection,
		IsConcreteClass:       isConcreteClass,
		HasAccessibleNoArgCtr: hasAccessibleNoArgCtr,
		TestMethods:           testMethods,
	}, nil
}

func skipAttributes(r *byteReader) error {
	count, err := r.u2()
	if err != nil {
		return err
	}
	for i := 0; i < int(count); i++ {
		if err := r.skip(2); err != nil { // attribute_name_index
			return err
		}
		attrLen, err := r.u4()
		if err != nil {
			return err
		}
		if err := r.skip(int(attrLen)); err != nil {
			return err
		}
	}
	return nil
}

func findMainClasses(classesDir string) ([]MainCandidate, error) {
	var candidates []MainCandidate
	err := filepath.WalkDir(classesDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".class") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := parseClassFile(data)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if info.MainRank == 0 {
			return nil
		}
		simple := info.BinaryName
		if idx := strings.LastIndexByte(simple, '.'); idx >= 0 {
			simple = simple[idx+1:]
		}
		candidates = append(candidates, MainCandidate{
			ClassName:  info.BinaryName,
			SimpleName: simple,
			Rank:       info.MainRank,
			Nested:     strings.Contains(simple, "$"),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Nested != candidates[j].Nested {
			return !candidates[i].Nested
		}
		if candidates[i].Rank != candidates[j].Rank {
			return candidates[i].Rank > candidates[j].Rank
		}
		return candidates[i].ClassName < candidates[j].ClassName
	})
	return candidates, nil
}

func selectMainClass(candidates []MainCandidate, sourceName, explicitMain string) (string, error) {
	if explicitMain != "" {
		if !strings.Contains(explicitMain, ".") {
			var matches []MainCandidate
			for _, c := range candidates {
				if c.SimpleName == explicitMain {
					matches = append(matches, c)
				}
			}
			if len(matches) == 1 {
				return matches[0].ClassName, nil
			}
		}
		return explicitMain, nil
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no main method found in %s", sourceName)
	}

	pool := candidates
	var topLevel []MainCandidate
	for _, c := range candidates {
		if !c.Nested {
			topLevel = append(topLevel, c)
		}
	}
	if len(topLevel) > 0 {
		pool = topLevel
	}

	if len(pool) == 1 {
		return pool[0].ClassName, nil
	}

	base := strings.TrimSuffix(filepath.Base(sourceName), ".java")
	var baseMatches []MainCandidate
	for _, c := range pool {
		if c.SimpleName == base {
			baseMatches = append(baseMatches, c)
		}
	}
	if len(baseMatches) == 1 {
		return baseMatches[0].ClassName, nil
	}

	names := make([]string, len(pool))
	for i, c := range pool {
		names[i] = c.ClassName
	}
	return "", fmt.Errorf("multiple main classes found in %s (%s); pass --main <ClassName>", sourceName, strings.Join(names, ", "))
}

func jarUsesReflection(jarPath string) (bool, error) {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return false, err
	}
	defer zr.Close()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() || !strings.HasSuffix(f.Name, ".class") || strings.HasSuffix(f.Name, "module-info.class") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return false, err
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return false, err
		}
		info, err := parseClassFile(data)
		if err != nil {
			continue
		}
		if info.UsesReflection {
			return true, nil
		}
	}
	return false, nil
}

func classesDirUsesReflection(classesDir string) (bool, error) {
	found := false
	errStop := errors.New("reflection found")
	err := filepath.WalkDir(classesDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".class") || d.Name() == "module-info.class" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := parseClassFile(data)
		if err != nil {
			return nil
		}
		if info.UsesReflection {
			found = true
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return true, nil
	}
	return found, err
}

func findTestMethods(classesDir string) ([]TestMethod, error) {
	type classEntry struct {
		className   string
		simpleName  string
		packageName string
		methods     []parsedTestMethod
	}
	var classes []classEntry

	err := filepath.WalkDir(classesDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".class") || d.Name() == "module-info.class" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := parseClassFile(data)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if !info.IsConcreteClass || len(info.TestMethods) == 0 {
			return nil
		}

		pkg := ""
		simple := info.BinaryName
		if idx := strings.LastIndexByte(info.BinaryName, '.'); idx >= 0 {
			pkg = info.BinaryName[:idx]
			simple = info.BinaryName[idx+1:]
		}
		if strings.Contains(simple, "$") {
			return nil
		}

		classes = append(classes, classEntry{
			className:   info.BinaryName,
			simpleName:  simple,
			packageName: pkg,
			methods:     info.TestMethods,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(classes, func(i, j int) bool {
		return classes[i].className < classes[j].className
	})

	var out []TestMethod
	for _, c := range classes {
		for _, m := range c.methods {
			out = append(out, TestMethod{
				ClassName:   c.className,
				SimpleName:  c.simpleName,
				PackageName: c.packageName,
				MethodName:  m.Name,
				IsStatic:    m.IsStatic,
			})
		}
	}
	return out, nil
}
