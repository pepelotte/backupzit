package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestAccounts works on a real SAM hive (testdata/SAM.xz, from the regipy
// project's test data, MIT licence) with hivexsh and chntpw's tools.
func TestAccounts(t *testing.T) {
	for _, tool := range []string{"hivexsh", "hivexregedit", "sampasswd", "samusrgrp", "xz"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " missing")
		}
	}
	ctx := context.Background()
	sam := filepath.Join(t.TempDir(), "SAM")
	out, err := exec.Command("xz", "-dc", "testdata/SAM.xz").Output()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(sam, out, 0o644)
	merge := func(reg string) error {
		f := filepath.Join(t.TempDir(), "x.reg")
		_ = os.WriteFile(f, []byte("Windows Registry Editor Version 5.00\r\n\r\n"+reg), 0o644)
		return exec.Command("hivexregedit", "--merge", sam, f).Run()
	}
	find := func(rid uint32) account {
		l, err := listAccountsSAM(ctx, sam)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range l {
			if a.RID == rid {
				return a
			}
		}
		t.Fatalf("rid %x missing in %+v", rid, l)
		return account{}
	}
	p := find(0x3e8)
	if p.Name != "Preston" || !p.Admin || !p.PasswordSet || p.Disabled || p.Kind != "local" || p.LastLogon == "" {
		t.Fatalf("Preston: %+v", p)
	}
	adm := find(ridAdmin)
	if !adm.Disabled || adm.Kind != "builtin" || !contains(adm.Actions, "enable_admin") {
		t.Fatalf("Administrator: %+v", adm)
	}
	if err := applyAccount(ctx, sam, &p, "clear_password", merge); err != nil {
		t.Fatal(err)
	}
	if p := find(0x3e8); p.PasswordSet || contains(p.Actions, "clear_password") {
		t.Fatalf("password not cleared: %+v", p)
	}
	if err := applyAccount(ctx, sam, &adm, "enable_admin", merge); err != nil {
		t.Fatal(err)
	}
	if a := find(ridAdmin); a.Disabled || a.PasswordSet {
		t.Fatalf("administrator: %+v", a)
	}
	g := find(ridGuest)
	if err := applyAccount(ctx, sam, &g, "enable", merge); err != nil {
		t.Fatal(err)
	}
	if g := find(ridGuest); g.Disabled {
		t.Fatalf("guest still disabled: %+v", g)
	}
	// the hive is still a valid registry file
	if err := exec.Command("hivexsh", "-f", "/dev/null", sam).Run(); err != nil {
		t.Fatalf("hive broken: %v", err)
	}
}
