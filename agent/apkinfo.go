package main

import (
	"archive/zip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode/utf16"
)

// apkMeta: what the agent reads from the APK before installing. The package is checked against the
// never-allowed list; permissions, components, target SDK and split-APK markers go to the static
// check (apkpolicy.go).
type apkMeta struct {
	Package     string
	VersionCode int64
	VersionName string
	MinSdk      int // 0 = absent
	TargetSdk   int // 0 = absent (Android uses minSdk, or 1)
	// Permissions: android:name of every <uses-permission>, <uses-permission-sdk-23> and
	// <uses-permission-sdk-m>, anywhere in the XML (Android only considers direct children of
	// <manifest>; reading all of them only makes the check stricter).
	Permissions []string
	// Components: service/receiver/activity/activity-alias/provider with android:permission.
	Components []apkComponent
	// AppPermissions: android:permission of <application> (applies to components without their own).
	AppPermissions []string
	// Split APK: Split (split attribute of <manifest>: a configuration/resource APK, not the base),
	// android:isFeatureSplit, android:isSplitRequired, android:requiredSplitTypes and <uses-split>.
	Split              string
	FeatureSplit       bool
	SplitRequired      bool
	RequiredSplitTypes string
	UsesSplit          bool
	// Unresolved: security attribute that points to a resource (@string/…). Android resolves it
	// through resources.arsc; the agent does not read that file, so it refuses (fail closed).
	Unresolved []string
}

type apkComponent struct {
	Kind       string // service, receiver, activity, activity-alias, provider
	Name       string
	Permission string
}

var errNoManifest = errors.New("APK sem AndroidManifest.xml legível")

// readApkMeta opens the APK (zip) and reads the compiled AndroidManifest.xml (Android binary XML). It
// does not depend on aapt or on anything installed on the host's computer.
func readApkMeta(path string) (apkMeta, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return apkMeta{}, fmt.Errorf("não é um APK (zip): %w", err)
	}
	defer zr.Close()
	var found *zip.File
	for _, f := range zr.File {
		if f.Name != "AndroidManifest.xml" {
			continue
		}
		if found != nil {
			// two manifests in the same zip: which one Android reads depends on the zip reader; don't risk it
			return apkMeta{}, fmt.Errorf("%w: AndroidManifest.xml repetido", errNoManifest)
		}
		found = f
	}
	if found == nil {
		return apkMeta{}, errNoManifest
	}
	if found.UncompressedSize64 > 8<<20 {
		return apkMeta{}, errNoManifest
	}
	rc, err := found.Open()
	if err != nil {
		return apkMeta{}, err
	}
	b, err := io.ReadAll(io.LimitReader(rc, 8<<20))
	rc.Close()
	if err != nil {
		return apkMeta{}, err
	}
	return parseAXMLManifest(b)
}

const (
	axmlTypeXML        = 0x0003
	axmlTypeStringPool = 0x0001
	axmlTypeResMap     = 0x0180
	axmlTypeStartElem  = 0x0102
	axmlUTF8Flag       = 1 << 8
	axmlTypeReference  = 0x01
	axmlTypeAttribute  = 0x02
	axmlTypeString     = 0x03
	axmlTypeIntDec     = 0x10
	axmlTypeIntHex     = 0x11
	axmlTypeIntBoolean = 0x12
)

// IDs of the android:* attributes (frameworks/base/core/res/res/values/public-final.xml). Android reads
// android:* attributes by resource ID (the binary XML's resource map), not by the text name: an APK
// can change the name ("name" → "x") and Android still reads android:name. That is why the agent
// compares by ID when there is one and only falls back to the name when the XML has no map.
const (
	attrName               = 0x01010003
	attrPermission         = 0x01010006
	attrMinSdkVersion      = 0x0101020c
	attrVersionCode        = 0x0101021b
	attrVersionName        = 0x0101021c
	attrTargetSdkVersion   = 0x01010270
	attrIsFeatureSplit     = 0x0101055b
	attrIsSplitRequired    = 0x01010591
	attrRequiredSplitTypes = 0x0101064e
)

type axmlAttr struct {
	name  string
	resID uint32
	raw   string
	typ   byte
	data  uint32
	pool  []string
}

// is: the attribute is android:<name> with ID id (by ID; without a map, by name).
func (a axmlAttr) is(id uint32, name string) bool {
	if a.resID != 0 {
		return a.resID == id
	}
	return a.name == name
}

// str: text value. ref=true when it points to a resource (the agent does not resolve it).
func (a axmlAttr) str() (s string, ref bool) {
	if a.raw != "" {
		return a.raw, false
	}
	switch a.typ {
	case axmlTypeString:
		return axmlStr(a.pool, a.data), false
	case axmlTypeReference, axmlTypeAttribute:
		return "", true
	}
	return "", false
}

// boolean: boolean value; ref=true when it points to a resource.
func (a axmlAttr) boolean() (v bool, ref bool) {
	switch a.typ {
	case axmlTypeIntBoolean, axmlTypeIntDec, axmlTypeIntHex:
		return a.data != 0, false
	case axmlTypeReference, axmlTypeAttribute:
		return false, true
	case axmlTypeString:
		s, _ := a.str()
		return s == "true", false
	}
	return false, false
}

// sdk: how Android reads minSdkVersion/targetSdkVersion (ParsingPackageUtils.parseUsesSdk): text
// is a preview-version codename (counts as the newest) unless it is a number; otherwise it is the
// value's integer.
func (a axmlAttr) sdk() int {
	if a.typ == axmlTypeString {
		s, _ := a.str()
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
		return 10000
	}
	return int(int32(a.data))
}

// parseAXMLManifest reads the whole binary XML: <manifest> (package, version, split), <uses-sdk>, the
// requested permissions and the components with android:permission.
func parseAXMLManifest(b []byte) (apkMeta, error) {
	le := binary.LittleEndian
	if len(b) < 8 || le.Uint16(b) != axmlTypeXML {
		return apkMeta{}, errNoManifest
	}
	pos := int(le.Uint16(b[2:]))
	var pool []string
	var resMap []uint32
	var m apkMeta
	elems := 0
	sawSdk := false
	for pos+8 <= len(b) {
		typ, hsize, csize := le.Uint16(b[pos:]), int(le.Uint16(b[pos+2:])), int(le.Uint32(b[pos+4:]))
		if csize < 8 || pos+csize > len(b) || hsize > csize || hsize < 8 {
			return apkMeta{}, errNoManifest
		}
		chunk := b[pos : pos+csize]
		switch typ {
		case axmlTypeStringPool:
			if pool != nil {
				return apkMeta{}, fmt.Errorf("%w: dois blocos de strings", errNoManifest)
			}
			p, err := axmlStrings(chunk, hsize)
			if err != nil {
				return apkMeta{}, err
			}
			pool = p
		case axmlTypeResMap:
			for i := hsize; i+4 <= len(chunk); i += 4 {
				resMap = append(resMap, le.Uint32(chunk[i:]))
			}
		case axmlTypeStartElem:
			if hsize+20 > len(chunk) {
				return apkMeta{}, errNoManifest
			}
			elems++
			if elems > 200000 {
				return apkMeta{}, errNoManifest
			}
			ext := chunk[hsize:]
			tag := axmlStr(pool, le.Uint32(ext[4:]))
			if elems == 1 && tag != "manifest" {
				return apkMeta{}, errNoManifest // the first element is always <manifest>
			}
			attrStart, attrSize, attrCount := int(le.Uint16(ext[8:])), int(le.Uint16(ext[10:])), int(le.Uint16(ext[12:]))
			if attrSize < 20 {
				return apkMeta{}, errNoManifest
			}
			attrs := make([]axmlAttr, 0, attrCount)
			for i := 0; i < attrCount; i++ {
				off := hsize + attrStart + i*attrSize
				if off+20 > len(chunk) {
					return apkMeta{}, errNoManifest // truncated attribute: Android would read something the agent did not see
				}
				a := chunk[off:]
				nameIdx := le.Uint32(a[4:])
				at := axmlAttr{name: axmlStr(pool, nameIdx), raw: axmlStr(pool, le.Uint32(a[8:])), typ: a[15], data: le.Uint32(a[16:]), pool: pool}
				if int(nameIdx) < len(resMap) {
					at.resID = resMap[nameIdx]
				}
				attrs = append(attrs, at)
			}
			m.element(tag, attrs, elems == 1, &sawSdk)
		}
		pos += csize
	}
	if elems == 0 || m.Package == "" {
		return apkMeta{}, errNoManifest
	}
	return m, nil
}

// element adds to apkMeta what matters from an element. Repeated attributes (the same ID twice, or
// one with an ID and another with only the name) all go in: the agent keeps the union, never less
// than what Android sees.
func (m *apkMeta) element(tag string, attrs []axmlAttr, root bool, sawSdk *bool) {
	unresolved := func(what string) { m.Unresolved = append(m.Unresolved, what) }
	switch {
	case root:
		for _, a := range attrs {
			switch {
			case a.resID == 0 && a.name == "package":
				m.Package, _ = a.str()
			case a.resID == 0 && a.name == "split":
				if s, ref := a.str(); s != "" || ref {
					m.Split = refMark(s, ref)
				}
			case a.is(attrVersionCode, "versionCode"):
				if a.typ == axmlTypeIntDec || a.typ == axmlTypeIntHex {
					m.VersionCode = int64(a.data)
				} else if s, _ := a.str(); s != "" {
					m.VersionCode, _ = strconv.ParseInt(s, 10, 64)
				}
			case a.is(attrVersionName, "versionName"):
				m.VersionName, _ = a.str()
			case a.is(attrIsFeatureSplit, "isFeatureSplit"):
				v, ref := a.boolean()
				m.FeatureSplit = m.FeatureSplit || v || ref
			case a.is(attrRequiredSplitTypes, "requiredSplitTypes"):
				if s, ref := a.str(); s != "" || ref {
					m.RequiredSplitTypes = refMark(s, ref)
				}
			}
		}
	case tag == "uses-sdk":
		if *sawSdk {
			return
		}
		*sawSdk = true
		for _, a := range attrs {
			switch {
			case a.is(attrMinSdkVersion, "minSdkVersion"):
				m.MinSdk = a.sdk()
			case a.is(attrTargetSdkVersion, "targetSdkVersion"):
				m.TargetSdk = a.sdk()
			}
		}
	case tag == "uses-permission" || tag == "uses-permission-sdk-23" || tag == "uses-permission-sdk-m":
		// Android reads the name with getNonResourceString: it ignores resource references
		for _, a := range attrs {
			if a.is(attrName, "name") {
				if s, _ := a.str(); s != "" {
					m.Permissions = append(m.Permissions, s)
				}
			}
		}
	case tag == "uses-split":
		m.UsesSplit = true
	case tag == "application":
		for _, a := range attrs {
			switch {
			case a.is(attrPermission, "permission"):
				s, ref := a.str()
				if ref {
					unresolved("application android:permission")
				} else if s != "" {
					m.AppPermissions = append(m.AppPermissions, s)
				}
			case a.is(attrIsSplitRequired, "isSplitRequired"):
				v, ref := a.boolean()
				m.SplitRequired = m.SplitRequired || v || ref
			}
		}
	case tag == "service" || tag == "receiver" || tag == "activity" || tag == "activity-alias" || tag == "provider":
		var name string
		var perms []string
		for _, a := range attrs {
			switch {
			case a.is(attrName, "name"):
				name, _ = a.str()
			case a.is(attrPermission, "permission"):
				// getNonConfigurationString: accepts a reference to text that does not change with the configuration
				s, ref := a.str()
				if ref {
					unresolved(tag + " android:permission")
				} else if s != "" {
					perms = append(perms, s)
				}
			}
		}
		for _, p := range perms {
			m.Components = append(m.Components, apkComponent{Kind: tag, Name: name, Permission: p})
		}
	}
}

// refMark: the value read or, if it points to a resource, a marker (what matters is that it is not empty).
func refMark(s string, ref bool) string {
	if ref {
		return "@recurso"
	}
	return s
}

func axmlStr(pool []string, i uint32) string {
	if i == 0xFFFFFFFF || int(i) >= len(pool) {
		return ""
	}
	return pool[i]
}

// axmlStrings decodes the string pool (UTF-8 or UTF-16).
func axmlStrings(c []byte, hsize int) ([]string, error) {
	le := binary.LittleEndian
	if len(c) < 28 {
		return nil, errNoManifest
	}
	count := int(le.Uint32(c[8:]))
	flags := le.Uint32(c[16:])
	start := int(le.Uint32(c[20:]))
	if count > 200000 || hsize+count*4 > len(c) || start > len(c) {
		return nil, errNoManifest
	}
	utf8 := flags&axmlUTF8Flag != 0
	out := make([]string, count)
	for i := 0; i < count; i++ {
		off := start + int(le.Uint32(c[hsize+i*4:]))
		if off >= len(c) {
			continue
		}
		if utf8 {
			// length in characters and then in bytes (1 or 2 bytes each)
			_, n1 := axmlLen8(c[off:])
			blen, n2 := axmlLen8(c[off+n1:])
			s := off + n1 + n2
			if n1 == 0 || n2 == 0 || s+blen > len(c) {
				continue
			}
			out[i] = string(c[s : s+blen])
		} else {
			if off+2 > len(c) {
				continue
			}
			n := int(le.Uint16(c[off:]))
			s := off + 2
			if n&0x8000 != 0 {
				if off+4 > len(c) {
					continue
				}
				n = (n&0x7FFF)<<16 | int(le.Uint16(c[off+2:]))
				s = off + 4
			}
			if s+n*2 > len(c) {
				continue
			}
			u := make([]uint16, n)
			for k := range u {
				u[k] = le.Uint16(c[s+k*2:])
			}
			out[i] = string(utf16.Decode(u))
		}
	}
	return out, nil
}

func axmlLen8(b []byte) (int, int) {
	if len(b) == 0 {
		return 0, 0
	}
	if b[0]&0x80 == 0 {
		return int(b[0]), 1
	}
	if len(b) < 2 {
		return 0, 0
	}
	return int(b[0]&0x7F)<<8 | int(b[1]), 2
}
