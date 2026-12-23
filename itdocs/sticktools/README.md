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

Etappe 2: Windows-Start reparieren (UEFI, wie bcdboot: Startdateien kopieren, vorhandene BCD
anpassen oder aus `BCD-Template` neu bauen, `bootx64.efi`, Eintrag per efibootmgr),
Festplatten-Treiber zurücksetzen (Start=0 für die Standard-Controller), Startpartition
kennzeichnen und Schreibschutz aufheben (GPT-Merkmale per sfdisk, Partmgr-Attribute und
SAN-Richtlinie in der Registry), Platte sicher löschen (NVMe Sanitize/Format, ATA Secure
Erase, sonst einmal Nullen; Stichprobe, Löschprotokoll als HTML).

Lokal testen ohne echte Platten: `ITDOCS_FAKE_DISKS=<datei.json> go run .` (Liste von `Disk` wie
in `disks.go`).

Etappe 3: Klonen (ganze Platte oder eine Partition; in freien Bereich, an Stelle einer Partition
oder auf eine ganze Platte; NTFS nur belegte Blöcke per partclone, kleineres Ziel über eine
device-mapper-Arbeitskopie im RAM, die die Quelle nie verändert; neue Kennungen mit Anpassung
von BCD und MountedDevices) und Partitionen bearbeiten (verkleinern, vergrößern, verschieben,
anlegen, löschen, formatieren, umbenennen; die alte Partitionstabelle liegt danach unter
`/run/itdocs/ptbackup/`).

Etappe 4: Dateien retten. Abbild per ddrescue (als Datei im Ordner „IT DOCS Rettung“ oder
1:1 auf eine Platte, drei Durchgänge, Mapfile zum Fortsetzen, Karte wie beim Oberflächentest).
Partition wiederherstellen: eigene Suche nach NTFS-, FAT32- und exFAT-Startbereichen und ihren
Sicherungen über die ganze Quelle, Reparatur des Startbereichs aus der Sicherung und Eintrag in
die Partitionstabelle (alte Werte unter `/run/itdocs/ptbackup/`). Suche mit drei Werkzeugen,
die die Quelle nur lesen: 1 RecuperaBit (über `itdocs-recuperabit`, nur Tiefensuche), 2 The
Sleuth Kit (`fls`/`icat`), 3 PhotoRec (nur Tiefensuche, Funde im Arbeitsordner). Funde werden
zusammengeführt (gleicher Pfad und Größe = eine Datei; ein Fund ohne Namen wird ausgeblendet,
wenn es eine Datei mit Namen gleicher Größe und Endung gibt). Rettungs-Explorer mit Ordnern,
Dateitypen und Filtern; gerettet wird nie auf die Quellplatte.

Lokaler Test der ganzen Kette: `ITDOCS_RB=<wrapper> ITDOCS_RESCUE_IMG=<bild.img> go test -run RescueOnImage`.

Etappe 6: Konten und Passwörter (lokale Windows-Konten aus der SAM: entsperren, aktivieren, Passwort leeren,
zu Administratoren, eingebauten Administrator aktivieren; mit chntpw-Werkzeugen und eigener Änderung der
Kontobits, SAM vorher in „IT DOCS Wartung“). Windows installieren: Setups aus der Partition `WINSETUP` des
Sticks (vom Management-Agenten angelegt), gewählte Version wird in den Hauptordner geschoben, GRUB startet
einmalig das Setup (`EFI/itdocs/grubenv`, `itdocs_next=winsetup`, danach `continue` = von der Platte starten).

Hardware testen (`hwinfo.go`, `hwtests.go`, `hwreport.go`, `web/hwtest.js`): Arbeitsspeicher (stressapptest),
Prozessor (stress-ng mit Prüfung), Grafik (glmark2 off-screen, glxinfo), Netzwerk (ethtool, Ping, Down-/Upload),
Mainboard und Sensoren (dmidecode, hwmon, Fehlerspeicher MCE/EDAC/AER, Akku, TPM) und Stresstest. Während des Tests
jede Sekunde Temperatur, Takt, Last, Leistung (RAPL), Lüfter. Bericht als HTML (Diagramme als SVG, Schriften als kleine
Teilmengen aus `fonts/`), als PDF gedruckt mit `itdocs-html2pdf` (WebKit) und abgelegt in `RCONFIG\Berichte`
(ältester zuerst gelöscht, wenn der Platz knapp wird). Lokaler Probelauf: `go test -tags hwlocal -run TestHWLocal`.
