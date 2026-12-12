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

func (reader *byteReader) u1() (byte, error) {
	if reader.pos+1 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := reader.data[reader.pos]
	reader.pos++
	return value, nil
}

func (reader *byteReader) u2() (uint16, error) {
	if reader.pos+2 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := binary.BigEndian.Uint16(reader.data[reader.pos : reader.pos+2])
	reader.pos += 2
	return value, nil
}

func (reader *byteReader) u4() (uint32, error) {
	if reader.pos+4 > len(reader.data) {
		return 0, errors.New("unexpected end of class file")
	}
	value := binary.BigEndian.Uint32(reader.data[reader.pos : reader.pos+4])
	reader.pos += 4
	return value, nil
}

func (reader *byteReader) skip(count int) error {
	if count < 0 || reader.pos+count > len(reader.data) {
		return errors.New("unexpected end of class file")
	}
	reader.pos += count
	return nil
}

func (reader *byteReader) bytes(count int) ([]byte, error) {
	if count < 0 || reader.pos+count > len(reader.data) {
		return nil, errors.New("unexpected end of class file")
	}
	slice := reader.data[reader.pos : reader.pos+count]
	reader.pos += count
	return slice, nil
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

func (pool *constPool) utf8At(index uint16) string {
	if int(index) < len(pool.utf8) {
		return pool.utf8[index]
	}
	return ""
}

func (pool *constPool) className(index uint16) string {
	if int(index) >= len(pool.classIdx) {
		return ""
	}
	return strings.ReplaceAll(pool.utf8At(pool.classIdx[index]), "/", ".")
}

func (pool *constPool) constValue(index uint16) string {
	if int(index) < len(pool.consts) && pool.consts[index] != "" {
		return pool.consts[index]
	}
	if int(index) < len(pool.stringIdx) && pool.stringIdx[index] != 0 {
		return "S:" + pool.utf8At(pool.stringIdx[index])
	}
	if int(index) < len(pool.utf8) && pool.utf8[index] != "" {
		return "U:" + pool.utf8[index]
	}
	return ""
}

func parseClassABI(data []byte) (classABIInfo, error) {
	reader := byteReader{data: data}

	magic, err := reader.u4()
	if err != nil {
		return classABIInfo{}, err
	}
	if magic != classMagic {
		return classABIInfo{}, fmt.Errorf("invalid class file magic: 0x%08x", magic)
	}
	if err := reader.skip(4); err != nil { // minor, major
		return classABIInfo{}, err
	}

	poolCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	if poolCount == 0 {
		return classABIInfo{}, errors.New("invalid constant pool count 0")
	}

	pool := constPool{
		utf8:      make([]string, poolCount),
		classIdx:  make([]uint16, poolCount),
		stringIdx: make([]uint16, poolCount),
		consts:    make([]string, poolCount),
	}

	for i := 1; i < int(poolCount); i++ {
		tag, err := reader.u1()
		if err != nil {
			return classABIInfo{}, err
		}
		switch tag {
		case 1: // CONSTANT_Utf8
			length, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			raw, err := reader.bytes(int(length))
			if err != nil {
				return classABIInfo{}, err
			}
			pool.utf8[i] = string(raw)
		case 3: // CONSTANT_Integer
			value, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.consts[i] = "I:" + strconv.FormatInt(int64(int32(value)), 10)
		case 4: // CONSTANT_Float
			bits, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.consts[i] = fmt.Sprintf("F:%08x", bits)
		case 5: // CONSTANT_Long
			high, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			low, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			value := (int64(high) << 32) | int64(low)
			pool.consts[i] = "J:" + strconv.FormatInt(value, 10)
			i++
		case 6: // CONSTANT_Double
			high, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			low, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.consts[i] = fmt.Sprintf("D:%08x%08x", high, low)
			i++
		case 7: // CONSTANT_Class
			nameIndex, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.classIdx[i] = nameIndex
		case 8: // CONSTANT_String
			stringIndex, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.stringIdx[i] = stringIndex
		case 9, 10, 11, 17, 18:
			if err := reader.skip(4); err != nil {
				return classABIInfo{}, err
			}
		case 12: // CONSTANT_NameAndType
			if err := reader.skip(2); err != nil {
				return classABIInfo{}, err
			}
			descIndex, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			pool.ntDescIdx = append(pool.ntDescIdx, descIndex)
		case 15: // CONSTANT_MethodHandle
			if err := reader.skip(3); err != nil {
				return classABIInfo{}, err
			}
		case 16, 19, 20:
			if err := reader.skip(2); err != nil {
				return classABIInfo{}, err
			}
		default:
			return classABIInfo{}, fmt.Errorf("unknown constant pool tag %d at index %d", tag, i)
		}
	}

	refsSet := make(map[string]struct{})
	addClassRef := func(internalName string) {
		for strings.HasPrefix(internalName, "[") {
			internalName = internalName[1:]
		}
		if strings.HasPrefix(internalName, "L") && strings.HasSuffix(internalName, ";") {
			internalName = internalName[1 : len(internalName)-1]
		}
		if internalName == "" || len(internalName) == 1 {
			return
		}
		refsSet[strings.ReplaceAll(internalName, "/", ".")] = struct{}{}
	}
	for _, nameIndex := range pool.classIdx {
		if nameIndex != 0 {
			addClassRef(pool.utf8At(nameIndex))
		}
	}
	for _, descIndex := range pool.ntDescIdx {
		extractDescriptorRefs(pool.utf8At(descIndex), refsSet)
	}

	classFlags, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	thisClass, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	binaryName := pool.className(thisClass)
	if binaryName == "" {
		return classABIInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}
	superClass, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	superName := ""
	if superClass != 0 {
		superName = pool.className(superClass)
	}

	interfaceCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	interfaces := make([]string, 0, interfaceCount)
	for i := 0; i < int(interfaceCount); i++ {
		ifaceIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		interfaces = append(interfaces, pool.className(ifaceIndex))
	}

	var allAnnotations []string

	// Fields.
	fieldCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var fieldABIs []string
	for i := 0; i < int(fieldCount); i++ {
		fieldFlags, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldNameIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldDescIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		fieldName := pool.utf8At(fieldNameIndex)
		fieldDesc := pool.utf8At(fieldDescIndex)
		extractDescriptorRefs(fieldDesc, refsSet)

		var fieldSignature, fieldConstValue string
		var fieldAnnotations []string
		attrCount, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		for j := 0; j < int(attrCount); j++ {
			attrNameIndex, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			attrLength, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			attrBytes, err := reader.bytes(int(attrLength))
			if err != nil {
				return classABIInfo{}, err
			}
			attrName := pool.utf8At(attrNameIndex)
			switch attrName {
			case "ConstantValue":
				if len(attrBytes) == 2 {
					fieldConstValue = pool.constValue(binary.BigEndian.Uint16(attrBytes))
				}
			case "Signature":
				if len(attrBytes) == 2 {
					fieldSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
					extractDescriptorRefs(fieldSignature, refsSet)
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
				if err == nil {
					for _, annotation := range annotations {
						fieldAnnotations = append(fieldAnnotations, attrName+":"+annotation)
						allAnnotations = append(allAnnotations, "F:"+fieldName+":"+attrName+":"+annotation)
					}
				}
			}
		}

		if fieldFlags&accPrivate != 0 {
			continue
		}
		sort.Strings(fieldAnnotations)
		fieldABIs = append(fieldABIs, fmt.Sprintf("F:%d:%s:%s:%s:%s:%s", fieldFlags, fieldName, fieldDesc, fieldSignature, fieldConstValue, strings.Join(fieldAnnotations, ",")))
	}

	// Methods.
	methodCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	var methodABIs []string
	for i := 0; i < int(methodCount); i++ {
		methodFlags, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodNameIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodDescIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		methodName := pool.utf8At(methodNameIndex)
		methodDesc := pool.utf8At(methodDescIndex)
		extractDescriptorRefs(methodDesc, refsSet)

		var methodSignature, methodAnnotationDefault string
		var methodExceptions, methodParams, methodAnnotations []string
		attrCount, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		for j := 0; j < int(attrCount); j++ {
			attrNameIndex, err := reader.u2()
			if err != nil {
				return classABIInfo{}, err
			}
			attrLength, err := reader.u4()
			if err != nil {
				return classABIInfo{}, err
			}
			attrBytes, err := reader.bytes(int(attrLength))
			if err != nil {
				return classABIInfo{}, err
			}
			attrName := pool.utf8At(attrNameIndex)
			switch attrName {
			case "Signature":
				if len(attrBytes) == 2 {
					methodSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
					extractDescriptorRefs(methodSignature, refsSet)
				}
			case "Exceptions":
				attrReader := byteReader{data: attrBytes}
				if exceptionCount, err := attrReader.u2(); err == nil {
					for excIdx := 0; excIdx < int(exceptionCount); excIdx++ {
						if classIndex, err := attrReader.u2(); err == nil {
							exceptionClass := pool.className(classIndex)
							methodExceptions = append(methodExceptions, exceptionClass)
							refsSet[exceptionClass] = struct{}{}
						}
					}
				}
			case "MethodParameters":
				attrReader := byteReader{data: attrBytes}
				if paramCount, err := attrReader.u1(); err == nil {
					for paramIdx := 0; paramIdx < int(paramCount); paramIdx++ {
						paramNameIndex, nameErr := attrReader.u2()
						paramFlags, flagsErr := attrReader.u2()
						if nameErr != nil || flagsErr != nil {
							break
						}
						methodParams = append(methodParams, fmt.Sprintf("%s#%d", pool.utf8At(paramNameIndex), paramFlags))
					}
				}
			case "AnnotationDefault":
				attrReader := byteReader{data: attrBytes}
				if defaultValue, err := decodeElementValue(&attrReader, &pool, refsSet); err == nil {
					methodAnnotationDefault = defaultValue
				}
			case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
				annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
				if err == nil {
					for _, annotation := range annotations {
						methodAnnotations = append(methodAnnotations, attrName+":"+annotation)
						allAnnotations = append(allAnnotations, "M:"+methodName+methodDesc+":"+attrName+":"+annotation)
					}
				}
			case "RuntimeVisibleParameterAnnotations", "RuntimeInvisibleParameterAnnotations":
				attrReader := byteReader{data: attrBytes}
				if paramCount, err := attrReader.u1(); err == nil {
					for paramIdx := 0; paramIdx < int(paramCount); paramIdx++ {
						if annotationCount, err := attrReader.u2(); err == nil {
							for annIdx := 0; annIdx < int(annotationCount); annIdx++ {
								if annotation, err := decodeAnnotation(&attrReader, &pool, refsSet); err == nil {
									entry := fmt.Sprintf("%s[%d]:%s", attrName, paramIdx, annotation)
									methodAnnotations = append(methodAnnotations, entry)
									allAnnotations = append(allAnnotations, "M:"+methodName+methodDesc+":"+entry)
								}
							}
						}
					}
				}
			}
		}

		if methodFlags&accPrivate != 0 || methodName == "<clinit>" {
			continue
		}
		sort.Strings(methodExceptions)
		sort.Strings(methodAnnotations)
		methodABIs = append(methodABIs, fmt.Sprintf("M:%d:%s:%s:%s:%s:%s:%s:%s",
			methodFlags, methodName, methodDesc, methodSignature,
			strings.Join(methodExceptions, ","),
			strings.Join(methodParams, ","),
			methodAnnotationDefault,
			strings.Join(methodAnnotations, ","),
		))
	}

	// Class attributes.
	var sourceFile, classSignature string
	var classAnnotations, innerClasses, permittedSubclasses, recordComponents []string
	classAttrCount, err := reader.u2()
	if err != nil {
		return classABIInfo{}, err
	}
	for i := 0; i < int(classAttrCount); i++ {
		attrNameIndex, err := reader.u2()
		if err != nil {
			return classABIInfo{}, err
		}
		attrLength, err := reader.u4()
		if err != nil {
			return classABIInfo{}, err
		}
		attrBytes, err := reader.bytes(int(attrLength))
		if err != nil {
			return classABIInfo{}, err
		}
		attrName := pool.utf8At(attrNameIndex)
		switch attrName {
		case "SourceFile":
			if len(attrBytes) == 2 {
				sourceFile = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
			}
		case "Signature":
			if len(attrBytes) == 2 {
				classSignature = pool.utf8At(binary.BigEndian.Uint16(attrBytes))
				extractDescriptorRefs(classSignature, refsSet)
			}
		case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
			annotations, err := decodeAnnotationsAttr(attrBytes, &pool, refsSet)
			if err == nil {
				for _, annotation := range annotations {
					classAnnotations = append(classAnnotations, attrName+":"+annotation)
					allAnnotations = append(allAnnotations, "C:"+attrName+":"+annotation)
				}
			}
		case "InnerClasses":
			attrReader := byteReader{data: attrBytes}
			if innerCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(innerCount); j++ {
					innerIndex, innerErr := attrReader.u2()
					outerIndex, outerErr := attrReader.u2()
					nameIndex, nameErr := attrReader.u2()
					innerFlags, flagsErr := attrReader.u2()
					if innerErr != nil || outerErr != nil || nameErr != nil || flagsErr != nil {
						break
					}
					// Include only named, non-private inner classes declared on or equal to this class.
					if nameIndex == 0 || innerFlags&accPrivate != 0 {
						continue
					}
					innerName := pool.className(innerIndex)
					outerName := ""
					if outerIndex != 0 {
						outerName = pool.className(outerIndex)
					}
					if innerName == binaryName || outerName == binaryName {
						innerClasses = append(innerClasses, fmt.Sprintf("%s:%s:%s:%d", innerName, outerName, pool.utf8At(nameIndex), innerFlags))
					}
				}
			}
		case "PermittedSubclasses":
			attrReader := byteReader{data: attrBytes}
			if subclassCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(subclassCount); j++ {
					if classIndex, err := attrReader.u2(); err == nil {
						subclassName := pool.className(classIndex)
						permittedSubclasses = append(permittedSubclasses, subclassName)
						refsSet[subclassName] = struct{}{}
					}
				}
			}
		case "Record":
			attrReader := byteReader{data: attrBytes}
			if componentCount, err := attrReader.u2(); err == nil {
				for j := 0; j < int(componentCount); j++ {
					compNameIndex, nameErr := attrReader.u2()
					compDescIndex, descErr := attrReader.u2()
					compAttrCount, attrCountErr := attrReader.u2()
					if nameErr != nil || descErr != nil || attrCountErr != nil {
						break
					}
					compName := pool.utf8At(compNameIndex)
					compDesc := pool.utf8At(compDescIndex)
					extractDescriptorRefs(compDesc, refsSet)
					var compSignature string
					var compAnnotations []string
					for compAttrIdx := 0; compAttrIdx < int(compAttrCount); compAttrIdx++ {
						compAttrNameIndex, attrNameErr := attrReader.u2()
						compAttrLength, attrLenErr := attrReader.u4()
						if attrNameErr != nil || attrLenErr != nil {
							break
						}
						compAttrBytes, err := attrReader.bytes(int(compAttrLength))
						if err != nil {
							break
						}
						compAttrName := pool.utf8At(compAttrNameIndex)
						switch compAttrName {
						case "Signature":
							if len(compAttrBytes) == 2 {
								compSignature = pool.utf8At(binary.BigEndian.Uint16(compAttrBytes))
								extractDescriptorRefs(compSignature, refsSet)
							}
						case "RuntimeVisibleAnnotations", "RuntimeInvisibleAnnotations":
							if annotations, err := decodeAnnotationsAttr(compAttrBytes, &pool, refsSet); err == nil {
								for _, annotation := range annotations {
									compAnnotations = append(compAnnotations, compAttrName+":"+annotation)
									allAnnotations = append(allAnnotations, "R:"+compName+":"+compAttrName+":"+annotation)
								}
							}
						}
					}
					sort.Strings(compAnnotations)
					recordComponents = append(recordComponents, fmt.Sprintf("%s:%s:%s:%s", compName, compDesc, compSignature, strings.Join(compAnnotations, ",")))
				}
			}
		}
	}

	sort.Strings(fieldABIs)
	sort.Strings(methodABIs)
	sort.Strings(classAnnotations)
	sort.Strings(innerClasses)
	sort.Strings(permittedSubclasses)
	sort.Strings(allAnnotations)

	abiHasher := sha256.New()
	writePart := func(part string) {
		abiHasher.Write([]byte(strconv.Itoa(len(part))))
		abiHasher.Write([]byte{':'})
		abiHasher.Write([]byte(part))
		abiHasher.Write([]byte{0})
	}
	writePart(fmt.Sprintf("C:%d:%s:%s", classFlags, binaryName, superName))
	writePart(strings.Join(interfaces, ","))
	writePart(classSignature)
	writePart(strings.Join(classAnnotations, ";"))
	writePart(strings.Join(innerClasses, ";"))
	writePart(strings.Join(permittedSubclasses, ","))
	writePart(strings.Join(recordComponents, ";"))
	for _, fieldABI := range fieldABIs {
		writePart(fieldABI)
	}
	for _, methodABI := range methodABIs {
		writePart(methodABI)
	}

	annotationHasher := sha256.New()
	for _, annotation := range allAnnotations {
		annotationHasher.Write([]byte(annotation))
		annotationHasher.Write([]byte{0})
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
		AnnotationHash: hex.EncodeToString(annotationHasher.Sum(nil)[:16]),
		Refs:           refs,
	}, nil
}

func decodeAnnotationsAttr(data []byte, pool *constPool, refs map[string]struct{}) ([]string, error) {
	reader := byteReader{data: data}
	count, err := reader.u2()
	if err != nil {
		return nil, err
	}
	annotations := make([]string, 0, count)
	for i := 0; i < int(count); i++ {
		annotation, err := decodeAnnotation(&reader, pool, refs)
		if err != nil {
			return nil, err
		}
		annotations = append(annotations, annotation)
	}
	sort.Strings(annotations)
	return annotations, nil
}

func decodeAnnotation(reader *byteReader, pool *constPool, refs map[string]struct{}) (string, error) {
	typeIndex, err := reader.u2()
	if err != nil {
		return "", err
	}
	typeDesc := pool.utf8At(typeIndex)
	extractDescriptorRefs(typeDesc, refs)
	numPairs, err := reader.u2()
	if err != nil {
		return "", err
	}
	pairs := make([]string, 0, numPairs)
	for i := 0; i < int(numPairs); i++ {
		nameIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		value, err := decodeElementValue(reader, pool, refs)
		if err != nil {
			return "", err
		}
		pairs = append(pairs, pool.utf8At(nameIndex)+"="+value)
	}
	sort.Strings(pairs)
	return "@" + typeDesc + "(" + strings.Join(pairs, ",") + ")", nil
}

func decodeElementValue(reader *byteReader, pool *constPool, refs map[string]struct{}) (string, error) {
	tag, err := reader.u1()
	if err != nil {
		return "", err
	}
	switch tag {
	case 'B', 'C', 'D', 'F', 'I', 'J', 'S', 'Z', 's':
		constIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		return string(tag) + ":" + pool.constValue(constIndex), nil
	case 'e':
		typeIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		constNameIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		typeDesc := pool.utf8At(typeIndex)
		extractDescriptorRefs(typeDesc, refs)
		return "e:" + typeDesc + "." + pool.utf8At(constNameIndex), nil
	case 'c':
		classInfoIndex, err := reader.u2()
		if err != nil {
			return "", err
		}
		classDesc := pool.utf8At(classInfoIndex)
		extractDescriptorRefs(classDesc, refs)
		return "c:" + classDesc, nil
	case '@':
		return decodeAnnotation(reader, pool, refs)
	case '[':
		valueCount, err := reader.u2()
		if err != nil {
			return "", err
		}
		values := make([]string, 0, valueCount)
		for i := 0; i < int(valueCount); i++ {
			elemValue, err := decodeElementValue(reader, pool, refs)
			if err != nil {
				return "", err
			}
			values = append(values, elemValue)
		}
		return "[" + strings.Join(values, ",") + "]", nil
	default:
		return "", fmt.Errorf("unknown annotation element_value tag %q", tag)
	}
}

func extractDescriptorRefs(descriptor string, refs map[string]struct{}) {
	for i := 0; i < len(descriptor); i++ {
		if descriptor[i] != 'L' {
			continue
		}
		end := i + 1
		for end < len(descriptor) && descriptor[end] != ';' && descriptor[end] != '<' {
			end++
		}
		if end > i+1 && end < len(descriptor) {
			className := descriptor[i+1 : end]
			if strings.ContainsRune(className, '/') || !strings.ContainsAny(className, "()[") {
				refs[strings.ReplaceAll(className, "/", ".")] = struct{}{}
			}
		}
		i = end
	}
}

func parseClassFile(data []byte) (classInfo, error) {
	reader := byteReader{data: data}

	magic, err := reader.u4()
	if err != nil {
		return classInfo{}, err
	}
	if magic != classMagic {
		return classInfo{}, fmt.Errorf("invalid class file magic: 0x%08x", magic)
	}

	if err := reader.skip(2); err != nil { // minor_version
		return classInfo{}, err
	}
	majorVersion, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}

	poolCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	if poolCount == 0 {
		return classInfo{}, errors.New("invalid constant pool count 0")
	}

	utf8Pool := make([]string, poolCount)
	classNameIndex := make([]uint16, poolCount)
	var nameAndTypeDescIndices []uint16

	for i := 1; i < int(poolCount); i++ {
		tag, err := reader.u1()
		if err != nil {
			return classInfo{}, err
		}
		switch tag {
		case 1: // CONSTANT_Utf8
			length, err := reader.u2()
			if err != nil {
				return classInfo{}, err
			}
			raw, err := reader.bytes(int(length))
			if err != nil {
				return classInfo{}, err
			}
			utf8Pool[i] = string(raw)
		case 3, 4, 9, 10, 11, 17, 18:
			if err := reader.skip(4); err != nil {
				return classInfo{}, err
			}
		case 12: // CONSTANT_NameAndType
			if err := reader.skip(2); err != nil { // name_index
				return classInfo{}, err
			}
			descIndex, err := reader.u2()
			if err != nil {
				return classInfo{}, err
			}
			nameAndTypeDescIndices = append(nameAndTypeDescIndices, descIndex)
		case 5, 6: // CONSTANT_Long, CONSTANT_Double take 2 entries
			if err := reader.skip(8); err != nil {
				return classInfo{}, err
			}
			i++
		case 7: // CONSTANT_Class
			nameIndex, err := reader.u2()
			if err != nil {
				return classInfo{}, err
			}
			classNameIndex[i] = nameIndex
		case 8, 16, 19, 20:
			if err := reader.skip(2); err != nil {
				return classInfo{}, err
			}
		case 15: // CONSTANT_MethodHandle
			if err := reader.skip(3); err != nil {
				return classInfo{}, err
			}
		default:
			return classInfo{}, fmt.Errorf("unknown constant pool tag %d at index %d", tag, i)
		}
	}

	usesReflection := false
	for _, nameIndex := range classNameIndex {
		if nameIndex > 0 && int(nameIndex) < len(utf8Pool) && strings.HasPrefix(utf8Pool[nameIndex], "java/lang/reflect/") {
			usesReflection = true
			break
		}
	}
	if !usesReflection {
		for _, descIndex := range nameAndTypeDescIndices {
			if descIndex > 0 && int(descIndex) < len(utf8Pool) && strings.Contains(utf8Pool[descIndex], "Ljava/lang/reflect/") {
				usesReflection = true
				break
			}
		}
	}

	classFlags, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	thisClass, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	if int(thisClass) >= len(classNameIndex) {
		return classInfo{}, fmt.Errorf("invalid this_class index %d", thisClass)
	}
	thisNameIndex := classNameIndex[thisClass]
	if int(thisNameIndex) >= len(utf8Pool) || utf8Pool[thisNameIndex] == "" {
		return classInfo{}, fmt.Errorf("invalid class name index %d", thisNameIndex)
	}
	binaryName := strings.ReplaceAll(utf8Pool[thisNameIndex], "/", ".")

	if err := reader.skip(2); err != nil { // super_class
		return classInfo{}, err
	}
	interfaceCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	if err := reader.skip(int(interfaceCount) * 2); err != nil {
		return classInfo{}, err
	}

	fieldCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	for i := 0; i < int(fieldCount); i++ {
		if err := reader.skip(6); err != nil {
			return classInfo{}, err
		}
		if err := skipAttributes(&reader); err != nil {
			return classInfo{}, err
		}
	}

	methodCount, err := reader.u2()
	if err != nil {
		return classInfo{}, err
	}
	isConcreteClass := classFlags&(accInterface|accAbstract|accAnnotation|accModule|accSynthetic) == 0
	canRunInstanceMain := classFlags&(accInterface|accAbstract|accAnnotation|accModule) == 0
	bestRank := 0
	hasAccessibleNoArgCtr := false
	var rawTestMethods []parsedTestMethod

	for i := 0; i < int(methodCount); i++ {
		methodFlags, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		methodNameIndex, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		methodDescIndex, err := reader.u2()
		if err != nil {
			return classInfo{}, err
		}
		if err := skipAttributes(&reader); err != nil {
			return classInfo{}, err
		}

		if int(methodNameIndex) >= len(utf8Pool) || int(methodDescIndex) >= len(utf8Pool) {
			continue
		}
		methodName := utf8Pool[methodNameIndex]
		methodDesc := utf8Pool[methodDescIndex]

		if methodName == "<init>" && methodDesc == "()V" && methodFlags&(accPrivate|accSynthetic) == 0 {
			hasAccessibleNoArgCtr = true
			continue
		}

		if methodFlags&(accPrivate|accAbstract|accSynthetic|accBridge) != 0 {
			continue
		}

		isStatic := methodFlags&accStatic != 0
		isPublic := methodFlags&accPublic != 0

		if methodName == "main" {
			rank := 0
			switch {
			case isPublic && isStatic && methodDesc == "([Ljava/lang/String;)V":
				rank = 4
			case isStatic && methodDesc == "([Ljava/lang/String;)V":
				rank = 3
			case isStatic && methodDesc == "()V":
				rank = 2
			case !isStatic && canRunInstanceMain && (methodDesc == "([Ljava/lang/String;)V" || methodDesc == "()V"):
				rank = 1
			}
			if rank > bestRank {
				bestRank = rank
			}
		}

		if isConcreteClass && strings.HasPrefix(methodName, "test") && methodDesc == "()V" {
			rawTestMethods = append(rawTestMethods, parsedTestMethod{
				Name:     methodName,
				IsStatic: isStatic,
			})
		}
	}

	var testMethods []parsedTestMethod
	if isConcreteClass && len(rawTestMethods) > 0 {
		for _, testMethod := range rawTestMethods {
			if testMethod.IsStatic || hasAccessibleNoArgCtr {
				testMethods = append(testMethods, testMethod)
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

func skipAttributes(reader *byteReader) error {
	count, err := reader.u2()
	if err != nil {
		return err
	}
	for i := 0; i < int(count); i++ {
		if err := reader.skip(2); err != nil { // attribute_name_index
			return err
		}
		attrLength, err := reader.u4()
		if err != nil {
			return err
		}
		if err := reader.skip(int(attrLength)); err != nil {
			return err
		}
	}
	return nil
}

func findMainClasses(classesDir string) ([]MainCandidate, error) {
	var candidates []MainCandidate
	err := filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") {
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
		simpleName := info.BinaryName
		if idx := strings.LastIndexByte(simpleName, '.'); idx >= 0 {
			simpleName = simpleName[idx+1:]
		}
		candidates = append(candidates, MainCandidate{
			ClassName:  info.BinaryName,
			SimpleName: simpleName,
			Rank:       info.MainRank,
			Nested:     strings.Contains(simpleName, "$"),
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
			for _, candidate := range candidates {
				if candidate.SimpleName == explicitMain {
					matches = append(matches, candidate)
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
	for _, candidate := range candidates {
		if !candidate.Nested {
			topLevel = append(topLevel, candidate)
		}
	}
	if len(topLevel) > 0 {
		pool = topLevel
	}

	if len(pool) == 1 {
		return pool[0].ClassName, nil
	}

	baseName := strings.TrimSuffix(filepath.Base(sourceName), ".java")
	var baseMatches []MainCandidate
	for _, candidate := range pool {
		if candidate.SimpleName == baseName {
			baseMatches = append(baseMatches, candidate)
		}
	}
	if len(baseMatches) == 1 {
		return baseMatches[0].ClassName, nil
	}

	names := make([]string, len(pool))
	for i, candidate := range pool {
		names[i] = candidate.ClassName
	}
	return "", fmt.Errorf("multiple main classes found in %s (%s); pass --main <ClassName>", sourceName, strings.Join(names, ", "))
}

func jarUsesReflection(jarPath string) (bool, error) {
	zipReader, err := zip.OpenReader(jarPath)
	if err != nil {
		return false, err
	}
	defer zipReader.Close()

	for _, zipFile := range zipReader.File {
		if zipFile.FileInfo().IsDir() || !strings.HasSuffix(zipFile.Name, ".class") || strings.HasSuffix(zipFile.Name, "module-info.class") {
			continue
		}
		entryReader, err := zipFile.Open()
		if err != nil {
			return false, err
		}
		data, err := io.ReadAll(entryReader)
		_ = entryReader.Close()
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
	err := filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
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

	err := filepath.WalkDir(classesDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".class") || entry.Name() == "module-info.class" {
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

		packageName := ""
		simpleName := info.BinaryName
		if idx := strings.LastIndexByte(info.BinaryName, '.'); idx >= 0 {
			packageName = info.BinaryName[:idx]
			simpleName = info.BinaryName[idx+1:]
		}
		if strings.Contains(simpleName, "$") {
			return nil
		}

		classes = append(classes, classEntry{
			className:   info.BinaryName,
			simpleName:  simpleName,
			packageName: packageName,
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

	var testMethods []TestMethod
	for _, testClass := range classes {
		for _, method := range testClass.methods {
			testMethods = append(testMethods, TestMethod{
				ClassName:   testClass.className,
				SimpleName:  testClass.simpleName,
				PackageName: testClass.packageName,
				MethodName:  method.Name,
				IsStatic:    method.IsStatic,
			})
		}
	}
	return testMethods, nil
}
