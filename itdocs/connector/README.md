# backupzit-connector

Verbindet die itdocs-Management-Plattform (Supabase) mit der BackupZit-Konsole auf demselben Server. **Nur ausgehend:** Der Connector holt Aufträge ab, führt sie über die lokale BackupZit-API aus und meldet Ergebnisse und Zustand zurück. Er öffnet keinen Port.

```
Plattform (Supabase) ◄── HTTPS, Bearer-Token, IP-Freigabe ── Connector ──► BackupZit (127.0.0.1:8443)
                                                                │
                                                                └──► Backblaze B2 (Kundenbereiche anlegen)
```

## Installation

```bash
sudo apt install ./backupzit-connector_<version>_amd64.deb
sudo nano /etc/backupzit-connector/config.json      # Werte eintragen, siehe unten
sudo -u backupzit-connector backupzit-connector -check
sudo systemctl start backupzit-connector
journalctl -u backupzit-connector -f
```

`-check` prüft alle drei Verbindungen und schreibt pro Verbindung eine Zeile mit `ok` oder `FEHLER`.

## Konfiguration (`/etc/backupzit-connector/config.json`, Rechte 0600)

| Feld | Inhalt |
|---|---|
| `platform.url` | Endpunkt der Plattform (`…/functions/v1/backupzit-connector`) |
| `platform.token` | `BACKUPZIT_CONNECTOR_TOKEN` aus den Supabase-Secrets |
| `backupzit.token` | API-Token des Benutzers `svc-connector` (Rolle Administrator) |
| `backupzit.fingerprint` | Fingerabdruck des Konsolen-Zertifikats: `journalctl -u backupzit-server \| grep -o 'fingerprint=[^ ]*'` |
| `b2.key_id`, `b2.app_key` | Verwaltungsschlüssel für Backblaze: darf Buckets auflisten sowie Schlüssel anlegen und löschen |
| `b2.bucket` | gemeinsamer Backup-Bucket (privat, Object Lock aktiv) |
| `b2.lock_days` | Unveränderlichkeit neuer Kundenspeicher in Tagen (Standard 30) |
| `workspace.url` | Auftragsliste der Workspace-App für den Backup-Schlüssel: `https://itdocs.ai/api/public/backup` (optional) |
| `workspace.token` | auf diesem Server erzeugt (`openssl rand -hex 32`), dieselbe Zeichenfolge steht in der App als Secret `BACKUP_CONNECTOR_KEY` |
| `workspace.technician_actions` | Techniker-Sticks und Werkzeuge auch aus der Workspace-App, Standard `false` (optional) |

Geheimnisse können auch per Umgebungsvariable kommen: `BZC_PLATFORM_TOKEN`, `BZC_WORKSPACE_TOKEN`, `BZC_BACKUPZIT_TOKEN`, `BZC_B2_KEY_ID`, `BZC_B2_APP_KEY`.

## Kundenspeicher (`target.provision`)

Pro Kunde:
1. Ein Ordner `c-<kunden-uuid>/` im gemeinsamen Bucket. Der Ordnername enthält keinen Kundennamen.
2. Ein eigener B2-Schlüssel, beschränkt auf genau diesen Bucket und Ordner. Er darf nur Dateien auflisten, lesen, schreiben und löschen sowie Object-Lock-Fristen setzen. Er darf **keine** Buckets ändern, **keine** Schlüssel anlegen und Object Lock **nicht** umgehen.
3. Ein BackupZit-Speicherziel mit diesem Schlüssel: verschlüsselt, Object Lock (`lock_days`).

Der Kundenschlüssel bleibt in BackupZit und geht nicht an die Plattform. Die Plattform bekommt nur die Speicherziel-ID und einmalig den Wiederherstellungsschlüssel. Schlägt Schritt 3 fehl, löscht der Connector den gerade angelegten Schlüssel wieder. Ein zweiter Speicher für denselben Kunden wird abgelehnt.

## Auftragsarten

`target.provision`, `target.create`, `target.test`, `target.update`, `agent.enroll_code`, `agent.installer`, `agent.log`, `agent.browse`, `job.create`, `job.update`, `job.delete`, `job.run`, `job.restore_test`, `job.enable`, `job.disable`, `run.cancel`, `files.list`, `files.download`, `restore.to_folder`, `restore.files_original`, `restore.machine`, `restore.volumes`, `recovery.code`, `recovery.revoke`.

- **Lokale und Netzwerkziele** (`destination` bei `job.create`): Der Connector legt ein BackupZit-Ziel an, verschlüsselt mit dem Wiederherstellungsschlüssel des Cloud-Speichers des Kunden (`recovery_key_from`). Der Cloud-Speicher muss also zuerst bestehen. Derselbe Pfad wird wiederverwendet; bei einer Freigabe wird dabei das übergebene Kennwort gespeichert. Das Ziel steht als `destination_target` im Ergebnis.
- **`ext`-Felder**: Monate, Zeitraum, Wochentag im Monat, Zeitfenster mit Minuten und „Stunden seit der letzten Sicherung“ werden zu BackupZit-Zeitplänen. Aufbewahrung nach Alter wird in Anzahlen umgerechnet (z. B. 90 Tage → 90 tägliche). Gesperrte und gedrosselte Stunden des Leistungsfensters werden zu Sicherungsfenster und Bandbreitengrenze, wenn sie für alle Tage gleich und zusammenhängend sind. Was BackupZit nicht kann, kommt als `warnings` zurück.
- **`ext_disks`**: eine Platte → diese Platte (ganz oder Partitionen); mehrere → „alle internen Datenträger“.
- **`agent.browse`**: nur die Laufwerke aus dem Datenträgerbericht des Agenten; Ordner darunter kann BackupZit nicht auflisten.
- **`restore.machine` / `restore.volumes`**: je Zuordnung eine Wiederherstellung auf eine ganze Platte (`POST /runs/{id}/restore-disk`, Bestätigung des Löschens durch die Plattform). Einzelne Volumes ohne den Rest der Platte gehen nicht.
- **`key.show`** (Backup-Schlüssel für Kunden-Admins): `{"id_token", "public_key"}`. Der Connector prüft das ID-Token der Bestätigung selbst (Client `itdocs-confirm` am ID-Server `login.itdocs.ai`: Signatur, zweiter Faktor höchstens 5 Minuten vorher eingegeben (Ausstellung des Tokens), `nonce` = Aktion `backup.key.show` + Kunde + SHA-256 des Browser-Schlüssels, nur einmal), außerdem `itdocs_workspace_role = customer_admin` und `customer_id` der Organisation = Kunde des Auftrags, oder ein Techniker mit `itdocs_staff_admin_of` für diesen Kunden (nur am ID-Server gesetzt: `add-staff.sh --admin-of`). Dann liest er den Schlüssel des Cloud-Speichers und gibt ihn **nur verschlüsselt** für den Browser zurück (RSA-OAEP-256). `target.provision` und `target.create` liefern keinen Schlüssel mehr, nur `key_id`.
- **`recovery.code`**: `recovery.json` für den Wiederherstellungsstick, standardmäßig 24 Stunden gültig, für mehrere Starts; `recovery.revoke` widerruft die Codes des Kunden (oder eines Geräts).

## Wiederherstellung aus den Apps (Restore-Sticks)

Schnittstelle: `restore-00-schnittstelle.md` (Lovable-Auftrag). Kurz:

- **Sticks:** `stick.create` (Nummer je Kunde, `RESTORE-<n>`), `stick.revoke`, `stick.extend`,
  `stick.media` und `stick.progress` (nur Management-Plattform). `stick.media` legt einen
  Anmeldecode mit der Bezeichnung `itdocs:<kunde>:stick:<stick_id>` an (30 Tage, mehrfach) und gibt
  ihn in `restore.json` (`config_b64`) mit dem Abbild aus `restore_stick` zurück. Läuft der Stick ab
  oder wird gesperrt, widerruft der Connector die Codes.
- **Schreib-Protokoll je Stick** (`sticklog.go`): Jede Ausgabe von `stick.media` ist ein neuer
  Versuch mit `write_id`. Die Antwort enthält dazu `layout` (Aufbau des Abbilds), `image_version` und
  `config_size_bytes`. `stick.progress` nimmt `write_id`, `step`, `code`, `error` (Text für Kunden),
  `detail` (technisch) und `events` (Protokollzeilen von Plattform und Agent) an. Im Stand stehen je
  Stick `write.step/code/detail` und die letzten 30 Zeilen (`log`), alles mit `stick.log`. Ohne
  Meldung seit 15 Minuten: `failed`, Code `no_progress`. Fehler stehen auch im Journal
  (`restore stick write`). Nie im Protokoll: `config_b64`, Anmeldecode, Tokens.
  Reihenfolge: Je `write_id` übernimmt der Connector nur Meldungen mit höherem `seq` (vom Agenten,
  `result.seq`) und nach `final: true` bzw. `ready`/`failed` keine Zustandsänderung mehr; die
  Protokollzeilen solcher Meldungen werden trotzdem gespeichert. Das Protokoll wird nach `at` sortiert.
- **Geräte vom Stick** (`restore_agents`): Recovery-Agenten mit dieser Bezeichnung. Das Kennwort
  am Bildschirm ist aus der Agent-UUID abgeleitet (`pairingCode`).
- **`restore.start`:** Plan als Text, Bestätigung `backup.restore` + Kunde + SHA-256 des Plans,
  nur Admins des Kunden. Der Connector prüft den Plan gegen Backup und Zielgerät und legt je
  Zielplatte einen Lauf an (`POST /runs/{id}/restore-disk` mit `layout`).
- **Stand:** `kind = restore` (jede Minute, alle 5 s solange etwas läuft) und `kind = catalog`
  (alle 5 Minuten) an beide Apps. Zustand in `<state_dir>/restore-state.json`.
- VM, Tests und Notfall-Gateway antworten bis zum Notfall-Host mit „Notfall-Host noch nicht
  verbunden“.

### Techniker-Sticks und Fernwartung (`werkzeuge-00-schnittstelle.md`)

- **Techniker-Stick:** `stick.create` mit `kind = technician` (nur Management, Bestätigung
  `backup.stick.technician` + Techniker + Name, nur Rolle `itdocs-staff`). Gilt 90 Tage für alle
  Kunden, Anmeldecode `itdocs:00000000-0000-4000-8000-00000000ffff:stick:<id>` bis zum Ablauf.
  `restore.json` trägt Techniker, Name und Ablauf, **signiert** mit dem Schlüssel
  `<state_dir>/stick-sign.key` (entsteht beim ersten Mal). Der Stick prüft die Signatur mit dem
  öffentlichen Schlüssel `packaging/restore-stick/stick-sign.pub` und schaltet nur dann die
  Werkzeuge frei. Öffentlichen Schlüssel ausgeben:
  `sudo -u backupzit-connector backupzit-connector -stick-key`.
- `stick.extend` bei Techniker-Sticks: wieder 90 Tage (Bestätigung `backup.stick.extend`), danach
  den Stick neu schreiben (die Gültigkeit steht signiert auf dem Stick).
- Ein Techniker-Stick arbeitet für **einen** Kunden: den ersten, der ihn mit `stick.assign` wählt
  oder darauf etwas startet, bis zum Neustart des Sticks.
- **`mesh.settings`:** Die Management-Plattform schickt je Kunde (bzw. für die Techniker-Sticks)
  einen Link auf den Linux-Installer des MeshCentral-Agenten und seine SHA-256. Der Connector lädt
  ihn nach `<state_dir>/mesh/` und legt ihn als `mesh_agent_b64` in jedes neue `restore.json`.
- Die Workspace-App bekommt Techniker-Sticks, ihre Geräte und `tool_jobs` nicht zu sehen
  (`forWorkspace`), außer `workspace.technician_actions` ist an (siehe „Zweite Quelle“).

### Werkzeuge aus der Management-App (`tool.*`)

- `tool.inspect`, `tool.check`, `tool.run`, `tool.cancel`, `tool.rescue_list` (Management; Workspace-App nur mit
  `workspace.technician_actions`).
  `tool.run` braucht die Bestätigung `backup.tool` + Kunde + Agent + SHA-256 des Plans, nur Rolle
  `itdocs-staff`; ohne Bestätigung nur `disk_check`, `surface_scan`, `partition_scan`,
  `rescue_search`.
- Weg zum Stick: Postfach des Agenten in BackupZit (`POST /api/v1/agents/{id}/messages`, Antwort
  unter `GET …/messages/{mid}`). Der Agent holt Aufträge beim nächsten Abruf (Sticks alle 5 s),
  gibt sie an die Werkzeuge des Sticks (`127.0.0.1:8080/api/remote`, nur mit dem Schlüssel aus
  `/run/itdocs/remote-token`) und schickt die Antwort beim nächsten Abruf. Der Stand der
  Werkzeuge (Platten, Abbilder, Vorgänge, Wartung) kommt mit den Abrufen (`tools` am Agenten).
- Der Stick prüft jeden Plan selbst und lehnt ab, wenn sich die Platten seit der Anzeige geändert
  haben (Seriennummern) oder der Kunde „Wartung beenden“ gedrückt hat.
- `tool_jobs` merkt sich der Connector 7 Tage (`restore-state.json`).

## Zweite Quelle: Workspace-App

Den Backup-Schlüssel fordert die Workspace-App an, nicht die Management-Plattform. Der Connector
fragt deshalb zusätzlich alle `workspace_poll_seconds` (Standard 15) die Auftragsliste der
Workspace-App ab, nach einem Auftrag 2 Minuten lang alle 5 Sekunden, weil dann jemand davor sitzt
(`POST <workspace.url>/claim` mit `{"limit": 5}` → `{"commands": [...]}`, Ergebnis per
`POST <workspace.url>/result` mit `{"id", "status", "result", "error"}`, beides mit
`Authorization: Bearer <workspace.token>`). Von dort führt er nur `key.show` und die
Restore-Aufträge aus (`workspaceActions`), alle anderen lehnt er ab; den Stand schickt er an
`POST <workspace.url>/status`. Der Schlüssel läuft damit nie über die Management-Plattform.

### Techniker-Funktionen aus der Workspace-App (`workspace.technician_actions`, Standard `false`)

Ausgeschaltet bleibt alles wie oben. Mit `true` nimmt der Connector aus der Workspace-App zusätzlich
`stick.create` mit `kind: "technician"`, `stick.media`, `stick.progress`, `stick.assign`,
`stick.extend`, `stick.revoke` und `stick.log` für Techniker-Sticks sowie `tool.inspect`, `tool.check`,
`tool.run`, `tool.cancel` und `tool.rescue_list` an. Gesperrt bleiben `tool.accounts`,
`mesh.settings`, `stick.claim_code`, Backup-Jobs und Dateien.

Bestätigungen wie bei der Management-App, mit drei zusätzlichen Regeln, weil dieselbe App auch Kunden
benutzen und der Connector nicht sieht, wer fragt:

| Auftrag aus der Workspace-App | Zusätzlich nötig |
|---|---|
| `stick.media` bei Kunden-Sticks | `confirm_token`, Aktion `backup.stick.media` + `stick_id`, Rolle `itdocs-staff` (enthält einen Anmeldecode) |
| `stick.assign` | `confirm_token`, Aktion `backup.stick.assign` + `customer_id` + `agent_id`, Rolle `itdocs-staff` |
| `restore.start` auf einem Techniker-Stick | nur ein Techniker darf bestätigen, kein Kunden-Administrator |

Ein Techniker-Stick arbeitet von dort erst nach `stick.assign` für den Kunden, nicht schon durch die
erste Benutzung. Nach einem Neustart des Connectors oder des Sticks neu zuweisen.

Ohne zweiten Faktor bleiben wie bei Management: `stick.revoke`, `stick.log`, `stick.progress`,
`tool.inspect`, `tool.check`, `tool.cancel`, `tool.rescue_list` und die lesenden Werkzeuge. Die App muss
selbst prüfen, dass ein Techniker fragt und den Kunden betreuen darf.

Im Stand (`/status`, `kind: "restore"`) kommen Techniker-Sticks, ihre Geräte und die Vorgänge getrennt
unter `technician` (`sticks`, `restore_agents`, `tool_jobs`). Die App darf diesen Teil nur Technikern zeigen.

## Agent-Installation (`agent.installer`)

Nach der Freigabe durch einen Techniker auf dem Mesh-Server stellt die Plattform den Auftrag `agent.installer` ein. Der Connector:
1. erzeugt einen **Einmal-Enrollment-Code**, 24 Stunden gültig, mit der Kennung `itdocs:<customer_id>:<device_id>`. Der Agent, der sich damit anmeldet, trägt diese Kennung als `enroll_label`, und die Plattform ordnet ihn automatisch dem Gerät zu. Ein zweiter Agent kann mit demselben Code nicht registriert werden.
2. nimmt das **offizielle, signierte Agentenpaket** aus `/usr/share/backupzit/dist`: Windows als MSI, Linux als deb, bei RHEL-/Alma-/Rocky-/SUSE-Systemen als rpm. Es lädt das Paket über eine signierte URL zur Plattform hoch.
3. meldet pro Paket `sha256`, `size_bytes`, `version`, `package_type` und die Aufrufparameter zurück:
   - **msi:** `msiexec /i <datei> <install_args>`, mit `install_args` = `/qn /norestart ENROLLCODE=BZ1-…`
   - **deb/rpm:** Paket mit dem Paketmanager installieren, danach die Befehle aus `post_install` ausführen (`backupzit-agent enroll --if-not-enrolled --pending-ok --code BZ1-…`, `systemctl restart backupzit-agent`)
   - **Erfolgskontrolle:** `service_name` (immer `backupzit-agent`, unter Windows der Dienst „BackupZit Agent“, unter Linux die systemd-Unit) muss danach laufen.

Der Code in `install_args` bzw. `post_install` ist ein Geheimnis: nicht protokollieren und nach der Installation löschen.

## Tests

```bash
go test ./...                       # mit simulierter Plattform, B2 und Konsole
go test -tags e2e -run E2E -v ./... # gegen eine echte Konsole, siehe e2e_test.go
```
