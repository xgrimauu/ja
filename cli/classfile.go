package main

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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
