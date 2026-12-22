package main

// Connection test for "Netzwerk → Verbindung prüfen": why the stick does not
// reach the backup server. Each step says what it checked and what came
// out; the agent's own last lines (journal of backupzit-restore) are added.
// Never shown: the enrollment token.

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type diagStep struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Text   string `json:"text"`
	Advice string `json:"advice,omitempty"`
}

func netDiag(ctx context.Context) map[string]any {
	var steps []diagStep
	add := func(name string, ok bool, text, advice string) {
		steps = append(steps, diagStep{name, ok, text, advice})
	}
	n := currentNetwork()
	add("Netzwerk", n.IP != "", func() string {
		if n.IP == "" {
			return "keine IP-Adresse"
		}
		return n.IP + " (" + n.Interface + ")"
	}(), "Kabel prüfen oder WLAN wählen")

	var rc struct{ Server, Fingerprint string }
	b, err := os.ReadFile(configPath)
	if err == nil {
		_ = json.Unmarshal(b, &rc)
	}
	if rc.Server == "" {
		add("Stick-Daten", false, "restore.json fehlt oder ohne Serveradresse", "Stick neu schreiben")
		return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
	}
	u, err := url.Parse(rc.Server)
	if err != nil || u.Hostname() == "" {
		add("Stick-Daten", false, "Serveradresse unlesbar", "Stick neu schreiben")
		return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	host := u.Hostname()
	add("Stick-Daten", true, "Backup-Server "+host+", Port "+port, "")

	// clock: TLS fails with a wrong date
	add("Uhrzeit", true, "Uhr des Geräts: "+time.Now().UTC().Format("02.01.2006 15:04")+" UTC", "")

	c1, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(c1, host)
	if err != nil {
		add("Name auflösen (DNS)", false, err.Error(), "DNS-Server des Netzes antwortet nicht oder ist gesperrt. Unter Kabel einen DNS eintragen, z. B. 1.1.1.1")
		return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
	}
	add("Name auflösen (DNS)", true, host+" → "+strings.Join(addrs, ", "), "")

	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		adv := "Das Netz lässt diesen Port nicht hinaus (oft in Gastnetzen). Anderes Netz oder Kabel nehmen, oder Port " + port + " in der Firewall freigeben"
		// is the internet reachable at all?
		if c2, err2 := d.DialContext(ctx, "tcp", "1.1.1.1:443"); err2 == nil {
			c2.Close()
			adv = "Internet geht (Port 443), aber Port " + port + " zum Backup-Server ist gesperrt. Typisch für Gastnetze: Port " + port + " freigeben oder anderes Netz nehmen"
		} else {
			adv = "Auch sonst kein Internet (1.1.1.1:443 nicht erreichbar). Netz hat keinen Internetzugang oder verlangt eine Anmeldeseite"
		}
		add("Verbindung zum Server (TCP)", false, err.Error(), adv)
		return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
	}
	add("Verbindung zum Server (TCP)", true, "Port "+port+" erreichbar", "")
	tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, ServerName: host}) // #nosec G402 -- only to compare the fingerprint
	_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.Handshake(); err != nil {
		conn.Close()
		add("Verschlüsselung (TLS)", false, err.Error(), "Etwas im Netz fängt die Verbindung ab (Proxy, Anmeldeseite). Anderes Netz nehmen")
		return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
	}
	cs := tc.ConnectionState()
	tc.Close()
	if len(cs.PeerCertificates) > 0 {
		sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
		fp := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
		if rc.Fingerprint != "" && fp != rc.Fingerprint {
			add("Zertifikat", false, "Das Zertifikat passt nicht zum Backup-Server", "Etwas im Netz fängt die Verbindung ab (Proxy mit eigener Prüfung). Anderes Netz nehmen")
		} else {
			add("Zertifikat", true, "passt zum Backup-Server", "")
		}
		// clock check against the certificate's validity
		if now := time.Now(); now.Before(cs.PeerCertificates[0].NotBefore) || now.After(cs.PeerCertificates[0].NotAfter) {
			add("Uhrzeit", false, "Die Uhr des Geräts liegt außerhalb der Gültigkeit des Zertifikats", "Datum im BIOS prüfen")
		}
	}
	// HTTP answer of the server (no token)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // #nosec G402 -- reachability only
	if resp, err := hc.Get(strings.TrimRight(rc.Server, "/") + "/"); err == nil {
		resp.Body.Close()
		if dt, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
			diff := time.Since(dt)
			if diff > 5*time.Minute || diff < -5*time.Minute {
				add("Uhrzeit", false, fmt.Sprintf("Uhr des Geräts weicht %s vom Server ab", diff.Round(time.Minute)), "Datum und Uhrzeit im BIOS stellen")
			}
		}
		add("Server antwortet", true, fmt.Sprintf("HTTP %d", resp.StatusCode), "")
	} else {
		add("Server antwortet", false, err.Error(), "")
	}
	return map[string]any{"steps": steps, "agent_log": agentLog(ctx)}
}

func orStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// agentLog: the last lines of the stick's BackupZit agent.
func agentLog(ctx context.Context) []string {
	l := lines(ctx, "journalctl", "-u", "backupzit-restore", "-n", "60", "-o", "short-precise", "--no-pager")
	for i, s := range l { // never the enrollment code
		if strings.Contains(s, "BZ1-") || strings.Contains(strings.ToLower(s), "token") && strings.Contains(s, "=") {
			l[i] = "(Zeile mit Zugangsdaten ausgeblendet)"
		}
	}
	return l
}
