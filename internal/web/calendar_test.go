package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCalendarAppAndAPIs(t *testing.T) {
	srv, mux, _ := newContentStressServer(t)

	// 1. Home page lists Calendar as a built-in native app
	wHome := httptest.NewRecorder()
	reqHome := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHome.RemoteAddr = "127.0.0.1:54321"
	mux.ServeHTTP(wHome, reqHome)
	if wHome.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", wHome.Code)
	}
	if !strings.Contains(wHome.Body.String(), `href="/calendar"`) || !strings.Contains(wHome.Body.String(), "Calendar") {
		t.Fatalf("expected Calendar built-in app tile on Home page")
	}

	// 2. GET /calendar renders cleanly
	wCal := httptest.NewRecorder()
	reqCal := httptest.NewRequest(http.MethodGet, "/calendar", nil)
	reqCal.RemoteAddr = "127.0.0.1:54321"
	mux.ServeHTTP(wCal, reqCal)
	if wCal.Code != http.StatusOK {
		t.Fatalf("GET /calendar returned %d: %s", wCal.Code, wCal.Body.String())
	}
	body := wCal.Body.String()
	for _, want := range []string{"cal-days-grid", "cal-sun-kv", "cal-moon-svg", "Recover Date", "rec-moon-pos"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /calendar missing %q", want)
		}
	}
	for _, banned := range []string{"Big Dipper", "Jupiter", "Saturn", "constellation"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(banned)) {
			t.Errorf("GET /calendar should not reference %q (Sun and Moon only)", banned)
		}
	}

	// 3. Clock offset API: remote blocked, host succeeds & persists, reset works
	targetMS := time.Date(2030, 6, 21, 12, 0, 0, 0, time.UTC).UnixMilli()
	formClock := url.Values{"target_unix_ms": {strconv.FormatInt(targetMS, 10)}, "source": {"Sky recovery"}}
	reqRemoteClock := httptest.NewRequest(http.MethodPost, "/api/calendar/clock", strings.NewReader(formClock.Encode()))
	reqRemoteClock.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqRemoteClock.RemoteAddr = "192.168.1.55:12345"
	wRem := httptest.NewRecorder()
	mux.ServeHTTP(wRem, reqRemoteClock)
	if wRem.Code != http.StatusForbidden {
		t.Fatalf("expected remote /api/calendar/clock 403, got %d", wRem.Code)
	}

	reqLocalClock := httptest.NewRequest(http.MethodPost, "/api/calendar/clock", strings.NewReader(formClock.Encode()))
	reqLocalClock.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqLocalClock.RemoteAddr = "127.0.0.1:54321"
	wLoc := httptest.NewRecorder()
	mux.ServeHTTP(wLoc, reqLocalClock)
	if wLoc.Code != http.StatusOK {
		t.Fatalf("expected local /api/calendar/clock 200, got %d: %s", wLoc.Code, wLoc.Body.String())
	}
	var clockResp map[string]any
	if err := json.Unmarshal(wLoc.Body.Bytes(), &clockResp); err != nil {
		t.Fatalf("decode clock response: %v", err)
	}
	if clockResp["source"] != "Sky recovery" {
		t.Errorf("expected source 'Sky recovery', got %v", clockResp["source"])
	}
	clkState, _, _ := srv.loadCalendarState()
	if clkState.OffsetSec == 0 || clkState.Source != "Sky recovery" {
		t.Errorf("expected persisted non-zero offset, got %+v", clkState)
	}

	reqReset := httptest.NewRequest(http.MethodPost, "/api/calendar/clock", strings.NewReader("reset=1"))
	reqReset.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqReset.RemoteAddr = "127.0.0.1:54321"
	wReset := httptest.NewRecorder()
	mux.ServeHTTP(wReset, reqReset)
	if wReset.Code != http.StatusOK {
		t.Fatalf("reset clock failed: %d", wReset.Code)
	}
	clkState, _, _ = srv.loadCalendarState()
	if clkState.OffsetSec != 0 || clkState.Source != "" {
		t.Errorf("expected reset clock offset=0, got %+v", clkState)
	}

	// 4. Location API validates bounds & saves
	reqBadLoc := httptest.NewRequest(http.MethodPost, "/api/calendar/location", strings.NewReader("lat=120&lng=0"))
	reqBadLoc.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBadLoc.RemoteAddr = "127.0.0.1:54321"
	wBadLoc := httptest.NewRecorder()
	mux.ServeHTTP(wBadLoc, reqBadLoc)
	if wBadLoc.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid lat 400, got %d", wBadLoc.Code)
	}

	reqGoodLoc := httptest.NewRequest(http.MethodPost, "/api/calendar/location", strings.NewReader("lat=40.7128&lng=-74.006&tz_offset_min=-300&label=NYC"))
	reqGoodLoc.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqGoodLoc.RemoteAddr = "127.0.0.1:54321"
	wGoodLoc := httptest.NewRecorder()
	mux.ServeHTTP(wGoodLoc, reqGoodLoc)
	if wGoodLoc.Code != http.StatusOK {
		t.Fatalf("expected valid location 200, got %d", wGoodLoc.Code)
	}
	_, locState, _ := srv.loadCalendarState()
	if !locState.HasSaved || locState.Label != "NYC" || locState.TZOffsetMin != -300 {
		t.Errorf("unexpected saved location: %+v", locState)
	}

	// 5. Notes API: add, reject bad date, remote delete forbidden, local delete succeeds
	reqBadDate := httptest.NewRequest(http.MethodPost, "/api/calendar/notes", strings.NewReader("action=add&date=not-a-date&text=hi"))
	reqBadDate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBadDate.RemoteAddr = "127.0.0.1:54321"
	wBadDate := httptest.NewRecorder()
	mux.ServeHTTP(wBadDate, reqBadDate)
	if wBadDate.Code != http.StatusBadRequest {
		t.Fatalf("expected bad date 400, got %d", wBadDate.Code)
	}

	reqAdd := httptest.NewRequest(http.MethodPost, "/api/calendar/notes", strings.NewReader("action=add&date=2026-12-24&text=Check+generator+oil"))
	reqAdd.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqAdd.RemoteAddr = "127.0.0.1:54321"
	wAdd := httptest.NewRecorder()
	mux.ServeHTTP(wAdd, reqAdd)
	if wAdd.Code != http.StatusOK {
		t.Fatalf("expected add note 200, got %d: %s", wAdd.Code, wAdd.Body.String())
	}
	_, _, notes := srv.loadCalendarState()
	if len(notes["2026-12-24"]) != 1 || notes["2026-12-24"][0].Text != "Check generator oil" {
		t.Fatalf("unexpected notes after add: %+v", notes)
	}
	noteID := notes["2026-12-24"][0].ID

	reqRemDel := httptest.NewRequest(http.MethodPost, "/api/calendar/notes", strings.NewReader("action=delete&date=2026-12-24&id="+noteID))
	reqRemDel.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqRemDel.RemoteAddr = "192.168.1.55:12345"
	wRemDel := httptest.NewRecorder()
	mux.ServeHTTP(wRemDel, reqRemDel)
	if wRemDel.Code != http.StatusForbidden {
		t.Fatalf("expected remote note delete 403, got %d", wRemDel.Code)
	}

	reqLocDel := httptest.NewRequest(http.MethodPost, "/api/calendar/notes", strings.NewReader("action=delete&date=2026-12-24&id="+noteID))
	reqLocDel.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqLocDel.RemoteAddr = "127.0.0.1:54321"
	wLocDel := httptest.NewRecorder()
	mux.ServeHTTP(wLocDel, reqLocDel)
	if wLocDel.Code != http.StatusOK {
		t.Fatalf("expected local note delete 200, got %d", wLocDel.Code)
	}
	_, _, notes = srv.loadCalendarState()
	if len(notes["2026-12-24"]) != 0 {
		t.Fatalf("expected note deleted, got %+v", notes)
	}
}
