# itdocs-tools: Bildschirm und Werkzeuge des Restore-Sticks

Läuft auf dem IT-DOCS-Restore-Stick (`packaging/restore-stick`) und liefert die Oberfläche auf
`127.0.0.1:8080` (nur lokal). Der Kiosk-Browser (`itdocs-kiosk`) zeigt sie im Vollbild; aus der
Ferne sieht ein Techniker denselben Bildschirm über MeshCentral.

- **Kunden-Stick:** nur „Backup wiederherstellen“, Netzwerk, Neustart.
- **Techniker-Stick:** zusätzlich die Werkzeuge. Erkannt an der Signatur des Backup-Servers in
  `restore.json` (`stick_kind`, `technician`, `stick_name`, `expires_at`, `sig`), geprüft mit
  `/etc/itdocs/stick-sign.pub`. Abgelaufen oder ungültig: Kunden-Stick.

Werkzeuge in dieser Fassung: Platten prüfen (Zustand per smartctl, Oberflächentest), Dateien
(Explorer auf NTFS/FAT/exFAT, Textdateien bearbeiten, Kopieren, BitLocker mit
Wiederherstellungsschlüssel), Registry des nicht laufenden Windows (hivexsh/hivexregedit).
Vor jeder Änderung landet das Original unter `IT DOCS Wartung` auf derselben Partition.

Lokal testen ohne echte Platten: `ITDOCS_FAKE_DISKS=<datei.json> go run .` (Liste von `Disk` wie
in `disks.go`).
