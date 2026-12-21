# itdocs-stick-ersteller: Restore-Stick unter Windows schreiben

Windows-Programm für Kunden und Techniker ohne Management-Agent. Ablauf:

1. In der App beim Stick „Stick-Ersteller“ wählen: die App zeigt einen Code (`stick.claim_code`,
   30 Minuten gültig, einmal benutzbar) und den Download dieses Programms.
2. Programm starten (fragt selbst nach Administratorrechten), Code eintippen.
3. Das Programm holt beim Backup-Server das verschlüsselte Medium (Abbild-Link, `restore.json`),
   listet die USB-Sticks (nie System- oder Startplatte), fragt nach Bestätigung und schreibt:
   Abbild direkt aus dem Download auf den Stick, Prüfsumme, dann `restore.json` als neues
   FAT-Dateisystem in die Partition `RCONFIG`, zuletzt die Partitionstabelle.

Adresse und Zertifikat des Backup-Servers kommen beim Bau hinein (`-ldflags -X main.serverURL=…
-X main.serverFingerprint=SHA256:…`, im Release aus den GitHub-Variablen `ITDOCS_CONSOLE_URL`
und `ITDOCS_CONSOLE_FINGERPRINT`).

Tests: `go test ./...` (mit mtools und dosfstools: ganzer Schreibvorgang auf eine Datei).
Außerhalb von Windows schreibt das Programm nur für Tests in die Datei `ITDOCS_CREATOR_TARGET`.
