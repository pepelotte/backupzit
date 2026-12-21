package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func seal(t *testing.T, code string, payload []byte) []byte {
	blk, _ := aes.NewCipher(claimKey(code))
	gcm, _ := cipher.NewGCM(blk)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return gcm.Seal(nonce, nonce, payload, []byte("itdocs-claim/v1"))
}

func TestClaimForm(t *testing.T) {
	if !validClaim("4f7k-2qxm") || validClaim("4F7K-2QX") || validClaim("4F7K-2QX0") {
		t.Fatal("validClaim")
	}
	if claimID("4f7k 2qxm") != claimID("4F7K-2QXM") {
		t.Fatal("normalising")
	}
}

// TestWriteStick builds a small GPT image with an RCONFIG partition and
// writes it as the program does; mtools reads restore.json back.
func TestWriteStick(t *testing.T) {
	if _, err := exec.LookPath("mtype"); err != nil {
		t.Skip("mtools missing")
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "stick.img")
	if err := os.WriteFile(img, make([]byte, 40<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sfdisk", "-q", img)
	cmd.Stdin = strings.NewReader("label: gpt\nstart=2048, size=40960, type=C12A7328-F81F-11D2-BA4B-00A0C93EC93B, name=\"RESTORE\"\nstart=43008, size=32768, type=EBD0A0A2-B9E5-4433-87C0-68B6B72699C7, name=\"RCONFIG\"\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("sfdisk: %v %s", err, out)
	}
	data, _ := os.ReadFile(img)
	sum := sha256.Sum256(data)
	conf := []byte(`{"kind":"itdocs-restore-stick","token":"t"}`)
	m := medium{SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(data)), Label: "RESTORE-3", ConfigB64: base64.StdEncoding.EncodeToString(conf)}
	images := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer images.Close()
	imageClient = images.Client()
	m.ImageURL = images.URL + "/stick.img"

	code := "4F7K-2QXM"
	payload, _ := json.Marshal(m)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != pathClaim || req.ID != claimID(code) {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"blob": base64.StdEncoding.EncodeToString(seal(t, code, payload))})
	}))
	defer srv.Close()
	serverURL = srv.URL
	h := sha256.Sum256(srv.Certificate().Raw)
	serverFingerprint = "SHA256:" + base64.RawStdEncoding.EncodeToString(h[:])
	if _, err := fetchMedium("AAAA-BBBB"); err == nil {
		t.Fatal("unknown code accepted")
	}
	got, err := fetchMedium(strings.ToLower(code))
	if err != nil || got.Label != "RESTORE-3" {
		t.Fatalf("fetch: %+v %v", got, err)
	}
	serverFingerprint = "SHA256:AAAA"
	if _, err := fetchMedium(code); err == nil {
		t.Fatal("wrong certificate accepted")
	}

	target := filepath.Join(dir, "usb.img")
	if err := writeStick(usbDisk{Name: "Test", Size: 64 << 20, Path: target}, got, conf); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("mtype", "-i", target+"@@"+"22020096", "::restore.json").CombinedOutput()
	if err != nil || string(out) != string(conf) {
		t.Fatalf("restore.json: %v %q", err, out)
	}
	if out, err := exec.Command("mlabel", "-s", "-i", target+"@@22020096", "::").CombinedOutput(); err != nil || !strings.Contains(string(out), "RCONFIG") {
		t.Fatalf("label: %v %s", err, out)
	}
	if fsck, err := exec.LookPath("fsck.vfat"); err == nil {
		part := filepath.Join(dir, "rc.img")
		b, _ := os.ReadFile(target)
		_ = os.WriteFile(part, b[43008*512:(43008+32768)*512], 0o644)
		if out, err := exec.Command(fsck, "-n", part).CombinedOutput(); err != nil {
			t.Fatalf("fsck: %v %s", err, out)
		}
	}
	// a damaged image is refused
	data[5<<20] ^= 1
	if err := writeStick(usbDisk{Name: "Test", Size: 64 << 20, Path: filepath.Join(dir, "x.img")}, got, conf); err == nil || !strings.Contains(err.Error(), "Prüfsumme") {
		t.Fatalf("damaged image: %v", err)
	}
}
