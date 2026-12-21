// itdocs-stick-ersteller: the Windows program that writes an IT DOCS
// restore stick. The user types the code shown in the app; the program
// fetches the stick's medium from the backup server (encrypted with that
// code, handed out once), downloads the image, checks it and writes it and
// restore.json to a USB stick.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Set at build time (-ldflags -X): the backup server and its certificate.
var (
	serverURL         = ""
	serverFingerprint = "" // SHA256:<base64> of the certificate; empty = public CA
	version           = "dev"
)

const pathClaim = "/api/agent/stick-claim"

type medium struct {
	ImageURL  string `json:"image_url"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	Label     string `json:"label"`
	ConfigB64 string `json:"config_b64"`
}

var in = bufio.NewReader(os.Stdin)

func ask(prompt string) string {
	fmt.Print(prompt)
	s, _ := in.ReadString('\n')
	return strings.TrimSpace(s)
}

func main() {
	flag.StringVar(&serverURL, "server", serverURL, "backup server (for tests)")
	flag.StringVar(&serverFingerprint, "fingerprint", serverFingerprint, "certificate fingerprint (for tests)")
	flag.Parse()
	if !ensureAdmin() {
		return // started again with administrator rights
	}
	fmt.Println("IT DOCS · Restore-Stick erstellen (" + version + ")")
	fmt.Println()
	err := runCreator()
	if err != nil {
		fmt.Println()
		fmt.Println("Fehler:", err)
	}
	fmt.Println()
	ask("Zum Beenden die Eingabetaste drücken.")
	if err != nil {
		os.Exit(1)
	}
}

func runCreator() error {
	if serverURL == "" {
		return errors.New("diesem Programm fehlt die Adresse des Backup-Servers. Bitte das Programm neu herunterladen")
	}
	var code string
	for {
		code = ask("Code aus der App (z. B. 4F7K-2QXM): ")
		if validClaim(code) {
			break
		}
		fmt.Println("Der Code hat 8 Zeichen aus Buchstaben und Ziffern. Bitte noch einmal.")
	}
	fmt.Println("Der Code wird geprüft …")
	m, err := fetchMedium(code)
	if err != nil {
		return err
	}
	conf, err := base64.StdEncoding.DecodeString(m.ConfigB64)
	if err != nil || !json.Valid(conf) || m.SizeBytes <= 0 || len(m.SHA256) != 64 || !strings.HasPrefix(m.ImageURL, "https://") {
		return errors.New("der Backup-Server hat unvollständige Daten geschickt")
	}
	fmt.Printf("Gefunden: Stick %s.\n\n", m.Label)

	disks, err := listDisks()
	if err != nil {
		return err
	}
	var fit []usbDisk
	for _, d := range disks {
		if d.Size >= uint64(m.SizeBytes) {
			fit = append(fit, d)
		}
	}
	if len(fit) == 0 {
		return fmt.Errorf("kein passender USB-Stick gefunden. Gebraucht: mindestens %d GB. Stick einstecken und das Programm neu starten", (m.SizeBytes+999_999_999)/1_000_000_000)
	}
	fmt.Println("USB-Sticks:")
	for i, d := range fit {
		fmt.Printf("  %d) %s · %.1f GB\n", i+1, d.Name, float64(d.Size)/1e9)
	}
	var d usbDisk
	for {
		s := ask(fmt.Sprintf("Welcher Stick? (1-%d): ", len(fit)))
		n, err := strconv.Atoi(s)
		if err == nil && n >= 1 && n <= len(fit) {
			d = fit[n-1]
			break
		}
	}
	fmt.Printf("\nALLES auf „%s“ wird gelöscht.\n", d.Name)
	if strings.ToUpper(ask("Zum Bestätigen J eingeben: ")) != "J" {
		return errors.New("abgebrochen, nichts wurde verändert")
	}
	if err := writeStick(d, m, conf); err != nil {
		return err
	}
	fmt.Printf("\nFertig. Stick %s kann abgezogen werden.\n", m.Label)
	return nil
}

func httpClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if serverFingerprint != "" {
		fp := serverFingerprint
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, // #nosec G402 -- pinned below
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("no certificate")
				}
				h := sha256.Sum256(cs.PeerCertificates[0].Raw)
				if "SHA256:"+base64.RawStdEncoding.EncodeToString(h[:]) != fp {
					return errors.New("das Zertifikat des Backup-Servers passt nicht")
				}
				return nil
			}}
	}
	return &http.Client{Timeout: 60 * time.Second, Transport: tr}
}

func fetchMedium(code string) (*medium, error) {
	body, _ := json.Marshal(map[string]string{"id": claimID(code)})
	resp, err := httpClient().Post(strings.TrimRight(serverURL, "/")+pathClaim, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("der Backup-Server ist nicht erreichbar: %v", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		return nil, errors.New("zu viele Versuche. Bitte 10 Minuten warten")
	default:
		return nil, errors.New("der Code ist unbekannt, abgelaufen oder schon benutzt. Bitte in der App einen neuen Code holen")
	}
	var r struct {
		Blob string `json:"blob"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&r); err != nil {
		return nil, err
	}
	sealed, err := base64.StdEncoding.DecodeString(r.Blob)
	if err != nil {
		return nil, err
	}
	plain, err := openClaim(code, sealed)
	if err != nil {
		return nil, errors.New("die Daten passen nicht zum Code")
	}
	var m medium
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

const headSize = 1 << 20

var imageClient = &http.Client{}

// writeStick downloads the image straight onto the stick. The first MiB
// (partition table) is written last, after the check, so a broken download
// never leaves a stick that looks complete.
func writeStick(d usbDisk, m *medium, conf []byte) error {
	fmt.Println("\nDer Stick wird vorbereitet …")
	if err := prepareDisk(d); err != nil {
		return err
	}
	w, err := openDisk(d)
	if err != nil {
		return err
	}
	defer w.Close()
	resp, err := imageClient.Get(m.ImageURL)
	if err != nil {
		return fmt.Errorf("Download nicht möglich: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Download nicht möglich: %s", resp.Status)
	}
	h := sha256.New()
	head := make([]byte, 0, headSize)
	buf := make([]byte, 4<<20)
	var pos int64
	start, last := time.Now(), time.Time{}
	for {
		n, rerr := io.ReadFull(resp.Body, buf)
		if n > 0 {
			chunk := buf[:n]
			h.Write(chunk)
			if pos < headSize {
				k := min(int64(n), headSize-pos)
				head = append(head, chunk[:k]...)
				chunk = chunk[k:]
				pos += k
			}
			if len(chunk) > 0 {
				if err := writeAligned(w, chunk, pos); err != nil {
					return fmt.Errorf("Schreiben auf den Stick fehlgeschlagen: %v", err)
				}
				pos += int64(len(chunk))
			}
			if time.Since(last) > time.Second {
				last = time.Now()
				mbs := float64(pos) / 1e6 / time.Since(start).Seconds()
				fmt.Printf("\r  Herunterladen und Schreiben: %3d %% · %.0f MB/s   ", pos*100/m.SizeBytes, mbs)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("Download abgebrochen: %v", rerr)
		}
	}
	fmt.Printf("\r  Herunterladen und Schreiben: 100 %%              \n")
	if pos != m.SizeBytes || !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), m.SHA256) {
		return errors.New("das heruntergeladene Abbild ist beschädigt (Prüfsumme). Bitte noch einmal versuchen")
	}
	parts, err := gptParts(head)
	if err != nil {
		return err
	}
	var rc *gptPart
	for i := range parts {
		if parts[i].Name == "RCONFIG" {
			rc = &parts[i]
		}
	}
	if rc == nil {
		return errors.New("im Abbild fehlt die Partition RCONFIG")
	}
	fs, err := fat16((rc.End-rc.Start+1)*512, uint32(rc.Start), "RCONFIG", map[string][]byte{"restore.json": conf})
	if err != nil {
		return err
	}
	if err := writeAligned(w, fs, int64(rc.Start*512)); err != nil {
		return fmt.Errorf("Konfiguration nicht geschrieben: %v", err)
	}
	if err := writeAligned(w, head, 0); err != nil {
		return fmt.Errorf("Partitionstabelle nicht geschrieben: %v", err)
	}
	return w.Sync()
}

type diskWriter interface {
	io.WriterAt
	Sync() error
	Close() error
}

// writeAligned writes whole sectors (raw disks take nothing else).
func writeAligned(w diskWriter, b []byte, off int64) error {
	if r := len(b) % 4096; r != 0 {
		b = append(b, make([]byte, 4096-r)...)
	}
	_, err := w.WriteAt(b, off)
	return err
}

type usbDisk struct {
	Number int
	Name   string
	Size   uint64
	Path   string
}
