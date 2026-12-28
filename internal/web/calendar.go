// calendar.go powers Ark's offline Calendar, Sky Almanac, and Celestial Date/Time Recovery (/calendar).
//
// Persistence (zero new tables; uses the existing SQLite settings table):
//   - calendar_clock_offset_sec : int64 seconds added to host time.Now() so a recovered date/time
//                                 ticks live across restarts and LAN devices without OS admin rights.
//   - calendar_clock_source     : provenance label ("Sky recovery", "Manual", or empty for system clock).
//   - calendar_location         : JSON {lat, lng, tz_offset_min, label} shared default observer location.
//   - calendar_notes            : JSON map[YYYY-MM-DD][]CalendarNote short date notes (capped at 500).
package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type CalendarNote struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type CalendarLocation struct {
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	TZOffsetMin int     `json:"tz_offset_min"`
	Label       string  `json:"label"`
	HasSaved    bool    `json:"has_saved"`
}

type CalendarClockState struct {
	OffsetSec    int64  `json:"offset_sec"`
	ServerUnixMS int64  `json:"server_unix_ms"`
	Source       string `json:"source"`
	HostOS       string `json:"host_os"`
}

const (
	settingCalClockOffset = "calendar_clock_offset_sec"
	settingCalClockSource = "calendar_clock_source"
	settingCalLocation    = "calendar_location"
	settingCalNotes       = "calendar_notes"
	maxCalendarNotesTotal = 500
	maxCalendarNoteLen    = 240
)

func (s *Server) loadCalendarState() (CalendarClockState, CalendarLocation, map[string][]CalendarNote) {
	cfg := s.fetchSettings()
	clock := CalendarClockState{
		ServerUnixMS: time.Now().UTC().UnixMilli(),
		Source:       strings.TrimSpace(cfg[settingCalClockSource]),
		HostOS:       runtime.GOOS,
	}
	if raw := strings.TrimSpace(cfg[settingCalClockOffset]); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			clock.OffsetSec = v
		}
	}

	_, tzSec := time.Now().Zone()
	loc := CalendarLocation{
		Lat:         39.8283,
		Lng:         -98.5795,
		TZOffsetMin: tzSec / 60,
		Label:       "Default",
		HasSaved:    false,
	}
	if raw := strings.TrimSpace(cfg[settingCalLocation]); raw != "" {
		var parsed CalendarLocation
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil &&
			!math.IsNaN(parsed.Lat) && !math.IsNaN(parsed.Lng) &&
			parsed.Lat >= -90 && parsed.Lat <= 90 && parsed.Lng >= -180 && parsed.Lng <= 180 {
			parsed.HasSaved = true
			loc = parsed
		}
	}

	notes := make(map[string][]CalendarNote)
	if raw := strings.TrimSpace(cfg[settingCalNotes]); raw != "" {
		_ = json.Unmarshal([]byte(raw), &notes)
	}
	return clock, loc, notes
}

func isValidCalendarDate(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func newCalendarNoteID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func (s *Server) handleCalendarPage(w http.ResponseWriter, r *http.Request) {
	clock, loc, notes := s.loadCalendarState()
	pins := s.listMapPins()
	if !loc.HasSaved && len(pins) > 0 {
		loc.Lat = pins[0].Lat
		loc.Lng = pins[0].Lng
		loc.Label = pins[0].Title
	}

	clockJSON, _ := json.Marshal(clock)
	locJSON, _ := json.Marshal(loc)
	notesJSON, _ := json.Marshal(notes)
	pinsJSON, _ := json.Marshal(pins)

	data := PageData{
		Title:             "Calendar",
		ActiveNav:         "calendar",
		CalendarClockJSON: template.JS(clockJSON),
		CalendarLocJSON:   template.JS(locJSON),
		CalendarNotesJSON: template.JS(notesJSON),
		MapPinsJSON:       template.JS(pinsJSON),
	}
	s.render(w, r, "calendar.html", data)
}

func (s *Server) handleAPICalendarClock(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid form"})
		return
	}

	nowMS := time.Now().UTC().UnixMilli()
	var offsetSec int64
	source := ""

	if strings.TrimSpace(r.FormValue("reset")) == "1" {
		offsetSec = 0
		source = ""
	} else {
		targetStr := strings.TrimSpace(r.FormValue("target_unix_ms"))
		targetMS, err := strconv.ParseInt(targetStr, 10, 64)
		if err != nil || targetMS < -2208988800000 || targetMS > 7258118400000 { // 1900..2200
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid target timestamp"})
			return
		}
		offsetSec = (targetMS - nowMS) / 1000
		source = strings.TrimSpace(r.FormValue("source"))
		if len(source) > 48 {
			source = source[:48]
		}
		if source == "" {
			source = "Manual"
		}
	}

	if err := s.saveSettings(map[string]string{
		settingCalClockOffset: strconv.FormatInt(offsetSec, 10),
		settingCalClockSource: source,
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save clock offset"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"offset_sec":     offsetSec,
		"server_unix_ms": nowMS,
		"source":         source,
		"host_os":        runtime.GOOS,
	})
}

func (s *Server) handleAPICalendarLocation(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid form"})
		return
	}

	lat, err1 := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lat")), 64)
	lng, err2 := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lng")), 64)
	if err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsNaN(lng) || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "latitude must be -90..90 and longitude -180..180"})
		return
	}
	tzMin := 0
	if rawTZ := strings.TrimSpace(r.FormValue("tz_offset_min")); rawTZ != "" {
		v, err := strconv.Atoi(rawTZ)
		if err != nil || v < -720 || v > 840 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid timezone offset"})
			return
		}
		tzMin = v
	}
	label := strings.TrimSpace(r.FormValue("label"))
	if len(label) > 64 {
		label = label[:64]
	}
	if label == "" {
		label = "Saved Location"
	}

	loc := CalendarLocation{
		Lat:         math.Round(lat*100000) / 100000,
		Lng:         math.Round(lng*100000) / 100000,
		TZOffsetMin: tzMin,
		Label:       label,
		HasSaved:    true,
	}
	raw, _ := json.Marshal(loc)
	if err := s.saveSettings(map[string]string{settingCalLocation: string(raw)}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save location"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "location": loc})
}

func (s *Server) handleAPICalendarNotes(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid form"})
		return
	}

	action := strings.TrimSpace(r.FormValue("action"))
	dateKey := strings.TrimSpace(r.FormValue("date"))
	if !isValidCalendarDate(dateKey) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "date must be YYYY-MM-DD"})
		return
	}

	_, _, notes := s.loadCalendarState()

	switch action {
	case "delete":
		if !s.isAdminRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin or host access required to delete notes"})
			return
		}
		id := strings.TrimSpace(r.FormValue("id"))
		cur := notes[dateKey]
		kept := make([]CalendarNote, 0, len(cur))
		for _, n := range cur {
			if n.ID != id {
				kept = append(kept, n)
			}
		}
		if len(kept) == 0 {
			delete(notes, dateKey)
		} else {
			notes[dateKey] = kept
		}
	default: // add
		text := strings.TrimSpace(r.FormValue("text"))
		if text == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "note text required"})
			return
		}
		if len(text) > maxCalendarNoteLen {
			text = text[:maxCalendarNoteLen]
		}
		total := 0
		for _, list := range notes {
			total += len(list)
		}
		if total >= maxCalendarNotesTotal {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "note limit reached (500)"})
			return
		}
		notes[dateKey] = append(notes[dateKey], CalendarNote{
			ID:   newCalendarNoteID(),
			Text: text,
		})
	}

	raw, _ := json.Marshal(notes)
	if err := s.saveSettings(map[string]string{settingCalNotes: string(raw)}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save notes"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notes": notes})
}
