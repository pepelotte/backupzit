package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"
)

func TestTechnicianSignature(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	c := stickConfig{Kind: "itdocs-restore-stick", StickID: "s1", StickKind: "technician", StickName: "T-03",
		ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	c.Technician = &struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}{"t1", "Heiko Faiss"}
	c.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(signedText(c))))
	if !technicianOK(c, pub, time.Now()) {
		t.Fatal("valid stick refused")
	}
	if technicianOK(c, pub, time.Now().Add(2*time.Hour)) {
		t.Fatal("expired stick accepted")
	}
	c2 := c
	c2.StickName = "T-04"
	if technicianOK(c2, pub, time.Now()) {
		t.Fatal("changed stick accepted")
	}
	other, _, _ := ed25519.GenerateKey(nil)
	if technicianOK(c, other, time.Now()) {
		t.Fatal("other key accepted")
	}
}

func TestRegistryLines(t *testing.T) {
	v, ok := parseValueLine(`"ImagePath"=str(2):"System32\\drivers\\x.sys"`)
	if !ok || v.Type != "REG_EXPAND_SZ" || v.Edit != `System32\drivers\x.sys` {
		t.Fatalf("%+v", v)
	}
	v, _ = parseValueLine(`"Start"=dword:00000003`)
	if v.Type != "REG_DWORD" || v.Edit != "3" {
		t.Fatalf("%+v", v)
	}
	v, _ = parseValueLine(`"M"=hex(7):61,00,00,00,62,00,00,00,00,00`)
	if v.Type != "REG_MULTI_SZ" || v.Edit != "a\nb" {
		t.Fatalf("%+v", v)
	}
	l, err := regLine("Start", "REG_DWORD", "0x10")
	if err != nil || l != `"Start"=dword:00000010` {
		t.Fatal(l, err)
	}
	l, _ = regLine("N", "REG_SZ", "ä")
	if l != `"N"=hex(1):e4,00,00,00` {
		t.Fatal(l)
	}
}

func TestAttrNames(t *testing.T) {
	a := attrNames("RequiredPartition GUID:60,62,63")
	if len(a) != 4 || a[0] != "required" || a[3] != "no_letter" {
		t.Fatal(a)
	}
}
