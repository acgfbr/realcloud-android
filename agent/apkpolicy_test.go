package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

/*
Fixtures reais (só o AndroidManifest.xml compilado, para não pôr APKs grandes no repositório),
tirados dos APKs publicados no F-Droid em 09/12/2026:

  org.fossify.messages_27.apk (app de SMS, 6,8 MB)
    sha256 76cb0756d22fae9b8b24683d550d7391963b9b856d331dd536f74de8bf628674
  de.markusfisch.android.binaryeye_184.apk (leitor de QR, 7,5 MB)
    sha256 6995b9a4242ea54141ac0a31a8b933a764c84d64e45d6082a33d7d808fdabedb

O teste monta um APK (zip) com o manifesto e passa pelo mesmo caminho da instalação.
*/

func apkFromManifest(t *testing.T, manifest []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.apk")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("AndroidManifest.xml")
	w.Write(manifest)
	w, _ = zw.Create("classes.dex")
	w.Write([]byte("dex\n035\x00"))
	zw.Close()
	f.Close()
	return p
}

func fixtureMeta(t *testing.T, name string) apkMeta {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "apk", name))
	if err != nil {
		t.Fatal(err)
	}
	m, err := readApkMeta(apkFromManifest(t, b))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func deniedItems(err error) []string {
	var re *ApkRefusedError
	if !errors.As(err, &re) {
		return nil
	}
	return deniedNames(re.Items)
}

func containsPrefix(list []string, prefix string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func TestApkStaticRefusesSmsApp(t *testing.T) {
	m := fixtureMeta(t, "org.fossify.messages-27.AndroidManifest.xml")
	if m.Package != "org.fossify.messages" || m.TargetSdk != 36 {
		t.Fatalf("leitura: %+v", m)
	}
	err := checkApkStatic(m)
	if !errors.Is(err, ErrApkPermissions) || errCode(err) != "apk_permissions" {
		t.Fatalf("app de SMS tinha de ser recusado com apk_permissions: %v", err)
	}
	items := deniedItems(err)
	for _, want := range []string{"SEND_SMS", "READ_SMS", "RECEIVE_SMS", "RECEIVE_MMS", "WRITE_SMS", "CALL_PHONE"} {
		if !slices.Contains(items, want) {
			t.Errorf("faltou %s na lista: %v", want, items)
		}
	}
	// componentes protegidos por permissão de sistema (receptor de SMS, resposta por mensagem)
	for _, want := range []string{"BROADCAST_SMS (receiver ", "BROADCAST_WAP_PUSH (receiver ", "SEND_RESPOND_VIA_MESSAGE (service "} {
		if !containsPrefix(items, want) {
			t.Errorf("faltou o componente %q: %v", want, items)
		}
	}
	// o que é comum e não recusa (READ_PHONE_STATE é travada em tempo de execução)
	for _, no := range []string{"READ_PHONE_STATE", "READ_CONTACTS", "POST_NOTIFICATIONS"} {
		if slices.Contains(items, no) {
			t.Errorf("%s não devia recusar: %v", no, items)
		}
	}
	if !strings.Contains(err.Error(), "SEND_SMS") {
		t.Errorf("a mensagem tem de listar o que foi pedido: %v", err)
	}
}

func TestApkStaticAcceptsQrReader(t *testing.T) {
	m := fixtureMeta(t, "de.markusfisch.android.binaryeye-184.AndroidManifest.xml")
	if m.Package != "de.markusfisch.android.binaryeye" || m.TargetSdk != 37 || m.MinSdk != 21 || m.VersionCode != 184 {
		t.Fatalf("leitura: %+v", m)
	}
	if !slices.Contains(m.Permissions, "android.permission.CAMERA") {
		t.Fatalf("permissões: %v", m.Permissions)
	}
	if err := checkApkStatic(m); err != nil {
		t.Fatalf("leitor de QR tinha de passar: %v", err)
	}
}

func TestApkStaticHostApp(t *testing.T) {
	// o nosso app pede MANAGE_EXTERNAL_STORAGE e tem receptor de administrador: a checagem pega
	m, err := readApkMeta(filepath.Join("hostapk", "real-cloud-host.apk"))
	if err != nil {
		t.Fatal(err)
	}
	items := deniedItems(checkApkStatic(m))
	if !slices.Contains(items, "MANAGE_EXTERNAL_STORAGE") || !containsPrefix(items, "BIND_DEVICE_ADMIN (receiver ") {
		t.Fatalf("app do celular: %v", items)
	}
}

/* ---------- XML binário sintético (casos que o aapt2 não gera) ---------- */

type tAttr struct {
	name  string
	resID uint32 // 0 = sem ID no mapa de recursos
	str   string // valor em texto (typ string)
	typ   byte   // 0 = texto
	data  uint32
}

type tElem struct {
	tag   string
	attrs []tAttr
}

func sAttr(name string, id uint32, v string) tAttr { return tAttr{name: name, resID: id, str: v} }
func iAttr(name string, id uint32, typ byte, v uint32) tAttr {
	return tAttr{name: name, resID: id, typ: typ, data: v}
}

// buildAXML monta um AndroidManifest.xml compilado (elementos em sequência, sem aninhar: o leitor
// não depende da árvore).
func buildAXML(elems []tElem) []byte {
	le := binary.LittleEndian
	// strings com ID primeiro (o mapa de recursos cobre os primeiros índices)
	var pool []string
	idx := map[string]uint32{}
	var resIDs []uint32
	add := func(s string) uint32 {
		if i, ok := idx[s]; ok {
			return i
		}
		idx[s] = uint32(len(pool))
		pool = append(pool, s)
		return idx[s]
	}
	type key struct {
		n  string
		id uint32
	}
	withID := map[key]uint32{}
	for _, e := range elems {
		for _, a := range e.attrs {
			if a.resID != 0 {
				k := key{a.name, a.resID}
				if _, ok := withID[k]; !ok {
					// nome repetido com IDs diferentes vira outra entrada (sufixo invisível no teste)
					n := a.name
					for {
						if _, dup := idx[n]; !dup {
							break
						}
						n += "​"
					}
					withID[k] = add(n)
					resIDs = append(resIDs, a.resID)
				}
			}
		}
	}
	for _, e := range elems {
		add(e.tag)
		for _, a := range e.attrs {
			if a.resID == 0 {
				add(a.name)
			}
			if a.typ == 0 {
				add(a.str)
			}
		}
	}
	// bloco de strings (UTF-16)
	var data bytes.Buffer
	offs := make([]uint32, len(pool))
	for i, s := range pool {
		offs[i] = uint32(data.Len())
		u := utf16.Encode([]rune(s))
		binary.Write(&data, le, uint16(len(u)))
		binary.Write(&data, le, u)
		binary.Write(&data, le, uint16(0))
	}
	for data.Len()%4 != 0 {
		data.WriteByte(0)
	}
	var sp bytes.Buffer
	start := 28 + 4*len(pool)
	binary.Write(&sp, le, []uint16{axmlTypeStringPool, 28})
	binary.Write(&sp, le, []uint32{uint32(start + data.Len()), uint32(len(pool)), 0, 0, uint32(start), 0})
	binary.Write(&sp, le, offs)
	sp.Write(data.Bytes())
	var rm bytes.Buffer
	binary.Write(&rm, le, []uint16{axmlTypeResMap, 8})
	binary.Write(&rm, le, uint32(8+4*len(resIDs)))
	binary.Write(&rm, le, resIDs)
	var body bytes.Buffer
	for _, e := range elems {
		var c bytes.Buffer
		binary.Write(&c, le, []uint16{axmlTypeStartElem, 16})
		binary.Write(&c, le, uint32(16+20+20*len(e.attrs)))
		binary.Write(&c, le, []uint32{1, 0xFFFFFFFF, 0xFFFFFFFF, idx[e.tag]})
		binary.Write(&c, le, []uint16{20, 20, uint16(len(e.attrs)), 0, 0, 0})
		for _, a := range e.attrs {
			name := idx[a.name]
			if a.resID != 0 {
				name = withID[key{a.name, a.resID}]
			}
			raw, typ, d := uint32(0xFFFFFFFF), a.typ, a.data
			if a.typ == 0 {
				raw, typ, d = idx[a.str], axmlTypeString, idx[a.str]
			}
			binary.Write(&c, le, []uint32{0xFFFFFFFF, name, raw})
			binary.Write(&c, le, []uint16{8})
			c.Write([]byte{0, typ})
			binary.Write(&c, le, d)
		}
		body.Write(c.Bytes())
	}
	var out bytes.Buffer
	binary.Write(&out, le, []uint16{axmlTypeXML, 8})
	binary.Write(&out, le, uint32(8+sp.Len()+rm.Len()+body.Len()))
	out.Write(sp.Bytes())
	out.Write(rm.Bytes())
	out.Write(body.Bytes())
	return out.Bytes()
}

func manifestElems(extra ...tElem) []tElem {
	return append([]tElem{
		{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), iAttr("versionCode", attrVersionCode, axmlTypeIntDec, 7)}},
		{tag: "uses-sdk", attrs: []tAttr{iAttr("minSdkVersion", attrMinSdkVersion, axmlTypeIntDec, 24), iAttr("targetSdkVersion", attrTargetSdkVersion, axmlTypeIntDec, 34)}},
	}, extra...)
}

func parseSynthetic(t *testing.T, elems []tElem) apkMeta {
	t.Helper()
	m, err := readApkMeta(apkFromManifest(t, buildAXML(elems)))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestApkStaticSyntheticClean(t *testing.T) {
	m := parseSynthetic(t, manifestElems(
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.INTERNET")}},
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.QUERY_ALL_PACKAGES")}},
		tElem{tag: "application"},
		tElem{tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Job"), sAttr("permission", attrPermission, "android.permission.BIND_JOB_SERVICE")}},
	))
	if m.Package != "com.example.test" || m.VersionCode != 7 || m.TargetSdk != 34 {
		t.Fatalf("leitura: %+v", m)
	}
	if err := checkApkStatic(m); err != nil {
		t.Fatalf("app limpo recusado: %v", err)
	}
}

func TestApkStaticAttributeByResourceID(t *testing.T) {
	// o Android lê android:name pelo ID do recurso: trocar o texto do nome não engana a checagem
	m := parseSynthetic(t, manifestElems(
		tElem{tag: "uses-permission", attrs: []tAttr{sAttr("x", attrName, "android.permission.SEND_SMS")}},
		tElem{tag: "uses-permission-sdk-23", attrs: []tAttr{sAttr("name", attrName, "android.permission.READ_PHONE_NUMBERS")}},
	))
	items := deniedItems(checkApkStatic(m))
	if !slices.Contains(items, "SEND_SMS") || !slices.Contains(items, "READ_PHONE_NUMBERS") {
		t.Fatalf("nome ofuscado / sdk-23: %v", items)
	}
	// e um atributo "name" sem o ID (o Android ignora) não esconde o verdadeiro
	m = parseSynthetic(t, manifestElems(
		tElem{tag: "service", attrs: []tAttr{
			sAttr("name", attrName, ".A11y"),
			sAttr("permission", 0, "android.permission.BIND_JOB_SERVICE"),
			sAttr("p", attrPermission, "android.permission.BIND_ACCESSIBILITY_SERVICE"),
		}},
	))
	if items := deniedItems(checkApkStatic(m)); !containsPrefix(items, "BIND_ACCESSIBILITY_SERVICE (service .A11y)") {
		t.Fatalf("acessibilidade escondida: %v", items)
	}
}

func TestApkStaticComponentsAndApplication(t *testing.T) {
	cases := map[string]tElem{
		"BIND_VPN_SERVICE (service":                   {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Vpn"), sAttr("permission", attrPermission, "android.permission.BIND_VPN_SERVICE")}},
		"BIND_DEVICE_ADMIN (receiver":                 {tag: "receiver", attrs: []tAttr{sAttr("name", attrName, ".Admin"), sAttr("permission", attrPermission, "android.permission.BIND_DEVICE_ADMIN")}},
		"BIND_NOTIFICATION_LISTENER_SERVICE (service": {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".N"), sAttr("permission", attrPermission, "android.permission.BIND_NOTIFICATION_LISTENER_SERVICE")}},
		"BIND_INPUT_METHOD (service":                  {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".Ime"), sAttr("permission", attrPermission, "android.permission.BIND_INPUT_METHOD")}},
		"BIND_ACCESSIBILITY_SERVICE (application)":    {tag: "application", attrs: []tAttr{sAttr("permission", attrPermission, "android.permission.BIND_ACCESSIBILITY_SERVICE")}},
		"service android:permission → recurso":        {tag: "service", attrs: []tAttr{sAttr("name", attrName, ".R"), iAttr("permission", attrPermission, axmlTypeReference, 0x7f0d0001)}},
		"REQUEST_INSTALL_PACKAGES":                    {tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.REQUEST_INSTALL_PACKAGES")}},
		"WRITE_SECURE_SETTINGS":                       {tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.WRITE_SECURE_SETTINGS")}},
		"ANSWER_PHONE_CALLS":                          {tag: "uses-permission-sdk-m", attrs: []tAttr{sAttr("name", attrName, "android.permission.ANSWER_PHONE_CALLS")}},
	}
	for want, el := range cases {
		m := parseSynthetic(t, manifestElems(el))
		err := checkApkStatic(m)
		if errCode(err) != "apk_permissions" || !containsPrefix(deniedItems(err), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

func TestApkStaticSplitAndLegacy(t *testing.T) {
	split := map[string][]tElem{
		"split=config.arm64_v8a": {{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), sAttr("split", 0, "config.arm64_v8a")}}},
		"isSplitRequired":        manifestElems(tElem{tag: "application", attrs: []tAttr{iAttr("isSplitRequired", attrIsSplitRequired, axmlTypeIntBoolean, 0xFFFFFFFF)}}),
		"requiredSplitTypes=":    manifestElems()[:0],
		"uses-split":             manifestElems(tElem{tag: "uses-split", attrs: []tAttr{sAttr("name", attrName, "feature")}}),
		"isFeatureSplit":         {{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), iAttr("isFeatureSplit", attrIsFeatureSplit, axmlTypeIntBoolean, 1)}}},
	}
	split["requiredSplitTypes="] = []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test"), sAttr("requiredSplitTypes", attrRequiredSplitTypes, "base__abi")}}}
	for want, els := range split {
		err := checkApkStatic(parseSynthetic(t, els))
		if !errors.Is(err, ErrApkSplit) || errCode(err) != "apk_split" || !containsPrefix(deniedItems(err), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	// isSplitRequired=false não recusa
	if err := checkApkStatic(parseSynthetic(t, manifestElems(tElem{tag: "application", attrs: []tAttr{iAttr("isSplitRequired", attrIsSplitRequired, axmlTypeIntBoolean, 0)}}))); err != nil {
		t.Errorf("isSplitRequired=false: %v", err)
	}
	// alvo antigo (todas as permissões perigosas concedidas na instalação) e sem uses-sdk
	old := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}, {tag: "uses-sdk", attrs: []tAttr{iAttr("targetSdkVersion", attrTargetSdkVersion, axmlTypeIntDec, 22)}}}
	if items := deniedItems(checkApkStatic(parseSynthetic(t, old))); !slices.Contains(items, "targetSdkVersion 22") {
		t.Errorf("targetSdk 22: %v", items)
	}
	none := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}}
	if items := deniedItems(checkApkStatic(parseSynthetic(t, none))); !slices.Contains(items, "targetSdkVersion 1") {
		t.Errorf("sem uses-sdk: %v", items)
	}
	// codinome de versão de testes vale como a mais nova
	code := []tElem{{tag: "manifest", attrs: []tAttr{sAttr("package", 0, "com.example.test")}}, {tag: "uses-sdk", attrs: []tAttr{sAttr("targetSdkVersion", attrTargetSdkVersion, "Baklava")}}}
	if err := checkApkStatic(parseSynthetic(t, code)); err != nil {
		t.Errorf("codinome: %v", err)
	}
}

func TestApkMetaRejectsBrokenXML(t *testing.T) {
	b := buildAXML(manifestElems(tElem{tag: "uses-permission", attrs: []tAttr{sAttr("name", attrName, "android.permission.SEND_SMS")}}))
	// corta o último atributo: o Android leria algo que o agente não viu
	if _, err := parseAXMLManifest(b[:len(b)-10]); err == nil {
		t.Fatal("aceitou XML cortado")
	}
	// dois AndroidManifest.xml no mesmo zip
	p := filepath.Join(t.TempDir(), "dup.apk")
	f, _ := os.Create(p)
	zw := zip.NewWriter(f)
	for i := 0; i < 2; i++ {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "AndroidManifest.xml", Method: zip.Store})
		w.Write(b)
	}
	zw.Close()
	f.Close()
	if _, err := readApkMeta(p); err == nil {
		t.Fatal("aceitou manifesto repetido")
	}
}

func TestApkErrCodes(t *testing.T) {
	cases := map[string]error{
		"apk_permissions": &ApkRefusedError{Code: "apk_permissions"},
		"apk_split":       &ApkRefusedError{Code: "apk_split"},
		"apk_lockdown":    &ApkRefusedError{Code: "apk_lockdown"},
	}
	for want, err := range cases {
		if got := errCode(err); got != want {
			t.Errorf("errCode = %s, esperado %s", got, want)
		}
	}
	if !errors.Is(&ApkRefusedError{Code: "apk_lockdown"}, ErrApkLockdown) || errors.Is(&ApkRefusedError{Code: "apk_split"}, ErrApkPermissions) {
		t.Fatal("errors.Is")
	}
}
