package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Health is the short state of a disk (like CrystalDiskInfo).
type Health struct {
	State        string      `json:"state"` // ok | warning | bad | unknown
	Text         string      `json:"text"`
	Temperature  *int        `json:"temperature_c"`
	PowerOnHours *int        `json:"power_on_hours"`
	PowerCycles  *int        `json:"power_cycles"`
	WearPercent  *int        `json:"wear_percent"` // used life
	Reallocated  *int        `json:"reallocated"`
	Pending      *int        `json:"pending"`
	MediaErrors  *int        `json:"media_errors"`
	Firmware     string      `json:"firmware"`
	Attributes   []SmartAttr `json:"attributes"`
	SelfTest     string      `json:"self_test"`
	CheckedAt    string      `json:"checked_at"`
}

type SmartAttr struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Value     int    `json:"value"`
	Worst     int    `json:"worst"`
	Threshold int    `json:"threshold"`
	Raw       string `json:"raw"`
	State     string `json:"state"`
}

var (
	healthMu    sync.Mutex
	healthCache = map[string]*Health{}
)

func cachedHealth(dev string) *Health {
	healthMu.Lock()
	defer healthMu.Unlock()
	return healthCache[dev]
}

// German names for the SMART attributes that matter.
var attrDE = map[int]string{
	1: "Lesefehlerrate", 5: "Neu zugewiesene Sektoren", 9: "Betriebsstunden", 10: "Wiederholte Anläufe",
	12: "Einschaltvorgänge", 177: "Abnutzung (Wear Leveling)", 187: "Nicht korrigierbare Fehler",
	188: "Zeitüberschreitungen", 190: "Temperatur (Luftstrom)", 194: "Temperatur", 196: "Neuzuweisungen",
	197: "Wartende Sektoren", 198: "Nicht korrigierbare Sektoren", 199: "Übertragungsfehler (Kabel)",
	231: "Restlebensdauer", 233: "Abnutzung", 241: "Geschrieben gesamt", 242: "Gelesen gesamt",
}

type smartJSON struct {
	Firmware    string `json:"firmware_version"`
	SmartStatus *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current int `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours int `json:"hours"`
	} `json:"power_on_time"`
	PowerCycles *int `json:"power_cycle_count"`
	ATA         *struct {
		Table []struct {
			ID     int    `json:"id"`
			Name   string `json:"name"`
			Value  int    `json:"value"`
			Worst  int    `json:"worst"`
			Thresh int    `json:"thresh"`
			Raw    struct {
				Value  int64  `json:"value"`
				String string `json:"string"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		PercentageUsed int `json:"percentage_used"`
		MediaErrors    int `json:"media_errors"`
		AvailableSpare int `json:"available_spare"`
		SpareThreshold int `json:"available_spare_threshold"`
		CriticalWarn   int `json:"critical_warning"`
	} `json:"nvme_smart_health_information_log"`
	SelfTest *struct {
		Table []struct {
			Status struct {
				Passed *bool `json:"passed"`
			} `json:"status"`
		} `json:"table"`
	} `json:"ata_smart_self_test_log"`
}

func ip(v int) *int { return &v }

// readHealth runs smartctl and keeps the result for the inventory.
func readHealth(ctx context.Context, dev string) (*Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, _ := run(ctx, "smartctl", "-j", "-a", dev) // exit status is a bit mask; the JSON says enough
	var s smartJSON
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, fmt.Errorf("Zustand nicht lesbar: %v", err)
	}
	h := parseHealth(s)
	h.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	healthMu.Lock()
	healthCache[dev] = h
	healthMu.Unlock()
	return h, nil
}

func parseHealth(s smartJSON) *Health {
	h := &Health{State: "unknown", Text: "unbekannt", Firmware: s.Firmware, Attributes: []SmartAttr{}}
	if s.Temperature != nil && s.Temperature.Current > 0 {
		h.Temperature = ip(s.Temperature.Current)
	}
	if s.PowerOnTime != nil {
		h.PowerOnHours = ip(s.PowerOnTime.Hours)
	}
	h.PowerCycles = s.PowerCycles
	warn, bad := false, false
	if s.SmartStatus != nil {
		h.State, h.Text = "ok", "Gut"
		if !s.SmartStatus.Passed {
			bad = true
		}
	}
	if s.ATA != nil {
		for _, a := range s.ATA.Table {
			st := "ok"
			raw := a.Raw.Value
			switch a.ID {
			case 5, 196:
				h.Reallocated = ip(int(raw))
				if raw > 0 {
					st, warn = "warning", true
				}
			case 197:
				h.Pending = ip(int(raw))
				if raw > 0 {
					st, warn = "warning", true
				}
			case 198, 187:
				if raw > 0 {
					st, warn = "warning", true
				}
			case 177, 231, 233:
				if a.ID != 231 && a.Value > 0 && a.Value <= 100 {
					h.WearPercent = ip(100 - a.Value)
				}
			}
			if a.Thresh > 0 && a.Value <= a.Thresh {
				st, bad = "bad", true
			}
			name := attrDE[a.ID]
			if name == "" {
				name = a.Name
			}
			rawText := a.Raw.String
			if rawText == "" {
				rawText = fmt.Sprint(raw)
			}
			h.Attributes = append(h.Attributes, SmartAttr{ID: a.ID, Name: name, Value: a.Value, Worst: a.Worst,
				Threshold: a.Thresh, Raw: rawText, State: st})
		}
	}
	if s.NVMe != nil {
		n := s.NVMe
		h.WearPercent, h.MediaErrors = ip(n.PercentageUsed), ip(n.MediaErrors)
		if n.MediaErrors > 0 || n.PercentageUsed >= 90 {
			warn = true
		}
		if n.CriticalWarn != 0 || (n.SpareThreshold > 0 && n.AvailableSpare < n.SpareThreshold) || n.PercentageUsed >= 100 {
			bad = true
		}
		add := func(id int, name string, v int, st string) {
			h.Attributes = append(h.Attributes, SmartAttr{ID: id, Name: name, Value: v, Raw: fmt.Sprint(v), State: st})
		}
		add(1, "Lebensdauer verbraucht (%)", n.PercentageUsed, map[bool]string{true: "warning", false: "ok"}[n.PercentageUsed >= 90])
		add(2, "Reserve verfügbar (%)", n.AvailableSpare, "ok")
		add(3, "Medienfehler", n.MediaErrors, map[bool]string{true: "warning", false: "ok"}[n.MediaErrors > 0])
	}
	if s.SelfTest != nil && len(s.SelfTest.Table) > 0 && s.SelfTest.Table[0].Status.Passed != nil {
		h.SelfTest = map[bool]string{true: "bestanden", false: "fehlgeschlagen"}[*s.SelfTest.Table[0].Status.Passed]
		if !*s.SelfTest.Table[0].Status.Passed {
			warn = true
		}
	}
	switch {
	case bad:
		h.State, h.Text = "bad", "Defekt"
	case warn:
		h.State, h.Text = "warning", "Vorsicht"
	}
	return h
}
