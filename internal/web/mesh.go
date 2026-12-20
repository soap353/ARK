// Offline LoRa mesh radio page (/mesh): message/node persistence, delivery status, unread tracking,
// node health history, remote send queue (admin IPs -> host radio), AI helpers, GeoJSON/CSV/GPX export.
package web

import (
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	meshTimeLayout      = "2006-01-02 15:04:05"
	meshMaxMessages     = 5000
	meshHistoryKeepDays = 30
	meshOutboxTTL       = 10 * time.Minute
	meshHostFreshWindow = 12 * time.Second
	meshHistoryMinGap   = 60 * time.Second
)

var (
	meshMu        sync.Mutex
	meshHostSeen  time.Time
	meshHostConn  bool
	meshInserts   atomic.Int64
	meshAlterOnce sync.Once
)

// MeshMessageView represents a persisted LoRa / Meshtastic / MeshCore message.
type MeshMessageView struct {
	ID        string  `json:"id"`
	Protocol  string  `json:"protocol"`
	Direction string  `json:"direction"` // "rx" or "tx"
	Channel   string  `json:"channel"`
	FromID    string  `json:"from_id"`
	FromName  string  `json:"from_name"`
	ToID      string  `json:"to_id"`
	Body      string  `json:"body"`
	SNR       float64 `json:"snr"`
	RSSI      int     `json:"rssi"`
	PacketID  string  `json:"packet_id"`
	Status    string  `json:"status"` // tx: "sent" | "acked" | "failed"; rx: ""
	Unread    bool    `json:"unread"`
	CreatedAt string  `json:"created_at"`
}

// MeshNodeView represents a discovered LoRa / Meshtastic / MeshCore radio node.
type MeshNodeView struct {
	NodeID    string   `json:"node_id"`
	ShortName string   `json:"short_name"`
	LongName  string   `json:"long_name"`
	Hardware  string   `json:"hardware"`
	Role      string   `json:"role"`
	Protocol  string   `json:"protocol"`
	Lat       float64  `json:"lat"`
	Lng       float64  `json:"lng"`
	Battery   int      `json:"battery"`
	SNR       float64  `json:"snr"`
	RSSI      int      `json:"rssi"`
	Hops      int      `json:"hops"`
	Voltage   float64  `json:"voltage"`
	Temp        *float64 `json:"temp,omitempty"`
	Humidity    *float64 `json:"humidity,omitempty"`
	Pressure    *float64 `json:"pressure,omitempty"`
	SensorsJSON string   `json:"sensors_json,omitempty"`
	LastHeard   string   `json:"last_heard"`
}

// MeshHistoryPoint is one time-series sample of a node's link/battery/position health.
type MeshHistoryPoint struct {
	TS       string   `json:"ts"`
	SNR      float64  `json:"snr"`
	RSSI     int      `json:"rssi"`
	Battery  int      `json:"battery"`
	Hops     int      `json:"hops"`
	Lat      float64  `json:"lat"`
	Lng      float64  `json:"lng"`
	Voltage  float64  `json:"voltage"`
	Temp     *float64 `json:"temp,omitempty"`
	Humidity *float64 `json:"humidity,omitempty"`
	Pressure *float64 `json:"pressure,omitempty"`
}

// MeshOutboxItem is a message queued by an admin client for transmission by the host's radio.
type MeshOutboxItem struct {
	ID        string `json:"id"`
	Protocol  string `json:"protocol"`
	Channel   string `json:"channel"`
	ToID      string `json:"to_id"`
	Body      string `json:"body"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	CreatedAt string `json:"created_at"`
}

// MeshTracerouteView represents a completed multi-hop traceroute across Meshtastic, MeshCore, or generic LoRa.
type MeshTracerouteView struct {
	ID           string    `json:"id"`
	Protocol     string    `json:"protocol"`
	FromID       string    `json:"from_id"`
	ToID         string    `json:"to_id"`
	RouteTowards []string  `json:"route_towards"`
	SnrTowards   []float64 `json:"snr_towards"`
	RouteBack    []string  `json:"route_back"`
	SnrBack      []float64 `json:"snr_back"`
	RttMs        int       `json:"rtt_ms"`
	CreatedAt    string    `json:"created_at"`
}

// MeshTopologyEdge represents a directed RF link between two nodes derived from traceroutes or direct hops.
type MeshTopologyEdge struct {
	From     string  `json:"from"`
	To       string  `json:"to"`
	SNR      float64 `json:"snr"`
	HasSNR   bool    `json:"has_snr"`
	Kind     string  `json:"kind"` // "trace_fwd", "trace_back", "direct"
	Protocol string  `json:"protocol"`
}

func (s *Server) ensureMeshTables() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS mesh_messages (
			id TEXT PRIMARY KEY,
			protocol TEXT NOT NULL DEFAULT 'meshtastic',
			direction TEXT NOT NULL DEFAULT 'rx',
			channel TEXT NOT NULL DEFAULT '0',
			from_id TEXT NOT NULL DEFAULT '',
			from_name TEXT NOT NULL DEFAULT '',
			to_id TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			snr REAL NOT NULL DEFAULT 0,
			rssi INTEGER NOT NULL DEFAULT 0,
			packet_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			is_read INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_mesh_messages_created ON mesh_messages(created_at DESC);
		CREATE TABLE IF NOT EXISTS mesh_nodes (
			node_id TEXT PRIMARY KEY,
			short_name TEXT NOT NULL DEFAULT '',
			long_name TEXT NOT NULL DEFAULT '',
			hardware TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT '',
			protocol TEXT NOT NULL DEFAULT 'meshtastic',
			lat REAL NOT NULL DEFAULT 0,
			lng REAL NOT NULL DEFAULT 0,
			battery INTEGER NOT NULL DEFAULT -1,
			snr REAL NOT NULL DEFAULT 0,
			rssi INTEGER NOT NULL DEFAULT 0,
			hops INTEGER NOT NULL DEFAULT -1,
			voltage REAL NOT NULL DEFAULT 0,
			temp REAL,
			humidity REAL,
			pressure REAL,
			sensors_json TEXT NOT NULL DEFAULT '',
			last_heard DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS mesh_node_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			node_id TEXT NOT NULL,
			ts DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			snr REAL NOT NULL DEFAULT 0,
			rssi INTEGER NOT NULL DEFAULT 0,
			battery INTEGER NOT NULL DEFAULT -1,
			hops INTEGER NOT NULL DEFAULT -1,
			lat REAL NOT NULL DEFAULT 0,
			lng REAL NOT NULL DEFAULT 0,
			voltage REAL NOT NULL DEFAULT 0,
			temp REAL,
			humidity REAL,
			pressure REAL
		);
		CREATE INDEX IF NOT EXISTS idx_mesh_hist_node_ts ON mesh_node_history(node_id, ts DESC);
		CREATE TABLE IF NOT EXISTS mesh_outbox (
			id TEXT PRIMARY KEY,
			protocol TEXT NOT NULL DEFAULT 'meshtastic',
			channel TEXT NOT NULL DEFAULT '0',
			to_id TEXT NOT NULL DEFAULT '^all',
			body TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			error TEXT NOT NULL DEFAULT '',
			requested_by TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS mesh_traceroutes (
			id TEXT PRIMARY KEY,
			protocol TEXT NOT NULL DEFAULT 'meshtastic',
			from_id TEXT NOT NULL DEFAULT '',
			to_id TEXT NOT NULL DEFAULT '',
			route_towards TEXT NOT NULL DEFAULT '[]',
			snr_towards TEXT NOT NULL DEFAULT '[]',
			route_back TEXT NOT NULL DEFAULT '[]',
			snr_back TEXT NOT NULL DEFAULT '[]',
			rtt_ms INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_mesh_tr_created ON mesh_traceroutes(created_at DESC);
	`)
	// Upgrade databases created by earlier Ark versions (errors for existing columns are expected).
	meshAlterOnce.Do(func() {
		for _, stmt := range []string{
			`ALTER TABLE mesh_messages ADD COLUMN packet_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE mesh_messages ADD COLUMN status TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE mesh_messages ADD COLUMN is_read INTEGER NOT NULL DEFAULT 1`,
			`ALTER TABLE mesh_nodes ADD COLUMN hops INTEGER NOT NULL DEFAULT -1`,
			`ALTER TABLE mesh_nodes ADD COLUMN voltage REAL NOT NULL DEFAULT 0`,
			`ALTER TABLE mesh_nodes ADD COLUMN temp REAL`,
			`ALTER TABLE mesh_nodes ADD COLUMN humidity REAL`,
			`ALTER TABLE mesh_nodes ADD COLUMN pressure REAL`,
			`ALTER TABLE mesh_nodes ADD COLUMN sensors_json TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE mesh_nodes ADD COLUMN role TEXT NOT NULL DEFAULT ''`,
		} {
			_, _ = s.db.Exec(stmt)
		}
	})
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// meshThreadWhere maps a client thread key ("ch:<n>" or "dm:<id>") to a SQL predicate.
func meshThreadWhere(thread string) (string, []any) {
	thread = strings.TrimSpace(thread)
	switch {
	case strings.HasPrefix(thread, "ch:"):
		return `channel = ? AND (to_id = '^all' OR to_id = '')`, []any{strings.TrimPrefix(thread, "ch:")}
	case strings.HasPrefix(thread, "dm:"):
		id := strings.TrimPrefix(thread, "dm:")
		return `(from_id = ? OR to_id = ?) AND to_id != '^all' AND to_id != ''`, []any{id, id}
	}
	return "", nil
}

func (s *Server) listMeshMessages(limit int, query, thread string) []MeshMessageView {
	if s.db == nil {
		return []MeshMessageView{}
	}
	if limit <= 0 || limit > 500 {
		limit = 150
	}
	s.ensureMeshTables()
	var where []string
	var args []any
	if q := strings.TrimSpace(query); q != "" {
		like := "%" + escapeLike(q) + "%"
		where = append(where, `(body LIKE ? ESCAPE '\' OR from_name LIKE ? ESCAPE '\' OR from_id LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	if tw, ta := meshThreadWhere(thread); tw != "" {
		where = append(where, tw)
		args = append(args, ta...)
	}
	sqlStr := `SELECT id, protocol, direction, channel, from_id, from_name, to_id, body, snr, rssi, packet_id, status, is_read, created_at FROM mesh_messages`
	if len(where) > 0 {
		sqlStr += ` WHERE ` + strings.Join(where, ` AND `)
	}
	sqlStr += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return []MeshMessageView{}
	}
	defer rows.Close()
	out := make([]MeshMessageView, 0)
	for rows.Next() {
		var m MeshMessageView
		var isRead int
		if err := rows.Scan(&m.ID, &m.Protocol, &m.Direction, &m.Channel, &m.FromID, &m.FromName, &m.ToID, &m.Body, &m.SNR, &m.RSSI, &m.PacketID, &m.Status, &isRead, &m.CreatedAt); err == nil {
			m.Unread = m.Direction == "rx" && isRead == 0
			out = append(out, m)
		}
	}
	return out
}

func nullFloatPtr(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

var meshtasticHardwareNames = map[int]string{
	1: "T-Lora V2", 2: "T-Lora V1", 3: "T-Lora V2.1-1.6", 4: "T-Beam",
	5: "Heltec V2.0", 6: "T-Beam V0.7", 7: "T-Echo", 8: "T-Lora V1.1.3",
	9: "RAK4631", 10: "Heltec V2.1", 11: "Heltec V1", 12: "T-Beam S3 Core",
	13: "RAK11200", 14: "Nano G1", 15: "T-Lora V2.1-1.8", 16: "T-Lora T3-S3",
	17: "Nano G1 Explorer", 18: "Nano G2 Ultra", 19: "LoRa Type", 20: "WiPhone",
	25: "Station G1", 26: "RAK11310", 27: "SenseLoRa RP2040", 28: "SenseLoRa S3",
	29: "CanaryOne", 30: "RP2040 LoRa", 31: "Station G2", 32: "LoRa Relay V1",
	33: "nRF52840 DK", 34: "PPR", 35: "GenieBlocks", 36: "nRF52 Unknown",
	37: "Portduino", 38: "Android Sim", 39: "DIY V1", 40: "nRF52840 Dongle",
	41: "DR-DEV", 42: "M5Stack", 43: "Heltec V3", 44: "Heltec WSL V3",
	45: "BetaFPV 2400 TX", 46: "BetaFPV 900 Nano TX", 47: "RPi Pico",
	48: "Heltec Wireless Tracker", 49: "Heltec Wireless Paper", 50: "T-Deck",
	51: "T-Watch S3", 52: "Picomputer S3", 53: "Heltec HT62", 54: "Ebyte ESP32-S3",
	55: "ESP32-S3 Pico", 56: "Chatter 2", 57: "Heltec Wireless Paper V1.0",
	58: "Heltec Wireless Tracker V1.0", 59: "unPhone", 60: "TD-LORAC",
	61: "CDEBYTE EoRa-S3", 62: "TWC Mesh V4", 63: "nRF52 ProMicro DIY",
	64: "RadioMaster 900 Bandit", 65: "Heltec Capsule Sensor V3",
	66: "Heltec Vision Master T190", 67: "Heltec Vision Master E213",
	68: "Heltec Vision Master E290", 69: "Heltec Mesh Node T114",
	70: "SenseCAP Indicator", 71: "Seeed T1000-E", 72: "RAK3172",
	73: "Wio E5", 74: "RadioMaster 900 Bandit", 75: "ME25LS01 4Y10TD",
	76: "RP2040 Feather RFM95", 77: "M5Stack CoreBasic", 78: "M5Stack Core2",
	79: "RPi Pico 2", 80: "M5Stack CoreS3", 81: "Seeed Xiao S3",
	82: "MS24SF1", 83: "T-Lora C6", 84: "Wismesh Tap", 85: "Routastic",
	86: "Mesh-Tab", 87: "MeshLink", 88: "Private HW", 89: "RAK2560",
	90: "Wio Tracker 1110", 91: "Muhzi", 92: "Heltec Capsule Sensor V3",
	93: "Reserved", 94: "Heltec MeshPocket", 95: "Seeed Solar Node",
	96: "NomadStar Meteor Pro", 97: "CrowPanel", 98: "Link32",
	99: "Seeed Wio Tracker L1", 100: "Seeed Wio Tracker L1 E-Ink",
	101: "Reserved", 102: "T-Deck Pro", 103: "T-Lora Pager",
	104: "GAT562 Mesh Trial Tracker",
	255: "Private HW",
}

var meshtasticRoleNames = map[int]string{
	0: "Client", 1: "Client Mute", 2: "Router", 3: "Router Client",
	4: "Repeater", 5: "Tracker", 6: "Sensor", 7: "TAK",
	8: "Client Hidden", 9: "Lost & Found", 10: "TAK Tracker",
	11: "Router Late", 12: "Client Base",
}

// meshHardwareName translates Meshtastic "HW#<id>" or numeric IDs to readable board names.
func meshHardwareName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	numStr := s
	if strings.HasPrefix(strings.ToUpper(s), "HW#") {
		numStr = strings.TrimSpace(s[3:])
	}
	if n, err := strconv.Atoi(numStr); err == nil {
		if n == 0 {
			return ""
		}
		if name, ok := meshtasticHardwareNames[n]; ok {
			return name
		}
		return fmt.Sprintf("HW#%d", n)
	}
	return s
}

// meshRoleName translates Meshtastic numeric role IDs or enum names to clean plain-text labels.
func meshRoleName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if n, err := strconv.Atoi(s); err == nil {
		if name, ok := meshtasticRoleNames[n]; ok {
			return name
		}
		return ""
	}
	switch strings.ToUpper(strings.ReplaceAll(s, " ", "_")) {
	case "CLIENT":
		return "Client"
	case "CLIENT_MUTE":
		return "Client Mute"
	case "ROUTER":
		return "Router"
	case "ROUTER_CLIENT":
		return "Router Client"
	case "REPEATER":
		return "Repeater"
	case "TRACKER":
		return "Tracker"
	case "SENSOR":
		return "Sensor"
	case "TAK", "TAK_CLIENT":
		return "TAK"
	case "CLIENT_HIDDEN":
		return "Client Hidden"
	case "LOST_AND_FOUND":
		return "Lost & Found"
	case "TAK_TRACKER":
		return "TAK Tracker"
	case "ROUTER_LATE":
		return "Router Late"
	case "CLIENT_BASE":
		return "Client Base"
	}
	return s
}

func (s *Server) listMeshNodes() []MeshNodeView {
	if s.db == nil {
		return []MeshNodeView{}
	}
	s.ensureMeshTables()
	rows, err := s.db.Query(`
		SELECT node_id, short_name, long_name, hardware, role, protocol, lat, lng, battery, snr, rssi, hops, voltage, temp, humidity, pressure, COALESCE(sensors_json, ''), strftime('%Y-%m-%d %H:%M:%S', last_heard)
		FROM mesh_nodes
		ORDER BY last_heard DESC
		LIMIT 200
	`)
	if err != nil {
		return []MeshNodeView{}
	}
	defer rows.Close()
	out := make([]MeshNodeView, 0)
	for rows.Next() {
		var n MeshNodeView
		var temp, hum, pres sql.NullFloat64
		if err := rows.Scan(&n.NodeID, &n.ShortName, &n.LongName, &n.Hardware, &n.Role, &n.Protocol, &n.Lat, &n.Lng, &n.Battery, &n.SNR, &n.RSSI, &n.Hops, &n.Voltage, &temp, &hum, &pres, &n.SensorsJSON, &n.LastHeard); err == nil {
			n.Hardware = meshHardwareName(n.Hardware)
			n.Role = meshRoleName(n.Role)
			if n.Role == "" && n.Protocol == "meshtastic" {
				n.Role = "Client"
			}
			n.Temp, n.Humidity, n.Pressure = nullFloatPtr(temp), nullFloatPtr(hum), nullFloatPtr(pres)
			out = append(out, n)
		}
	}
	return out
}

func (s *Server) meshUnreadCount() int {
	if s.db == nil {
		return 0
	}
	s.ensureMeshTables()
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM mesh_messages WHERE direction = 'rx' AND is_read = 0`).Scan(&n)
	return n
}

func (s *Server) meshOutboxPending() int {
	if s.db == nil {
		return 0
	}
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM mesh_outbox WHERE status IN ('pending','sending')`).Scan(&n)
	return n
}

func meshHostRadioOnline() bool {
	meshMu.Lock()
	defer meshMu.Unlock()
	return meshHostConn && time.Since(meshHostSeen) < meshHostFreshWindow
}

func (s *Server) pruneMesh() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM mesh_messages WHERE rowid NOT IN (SELECT rowid FROM mesh_messages ORDER BY created_at DESC, rowid DESC LIMIT ?)`, meshMaxMessages)
	_, _ = s.db.Exec(`DELETE FROM mesh_node_history WHERE ts < ?`, time.Now().AddDate(0, 0, -meshHistoryKeepDays).Format(meshTimeLayout))
	_, _ = s.db.Exec(`DELETE FROM mesh_outbox WHERE status IN ('sent','failed') AND updated_at < ?`, time.Now().AddDate(0, 0, -7).Format(meshTimeLayout))
}

func (s *Server) handleMeshPage(w http.ResponseWriter, r *http.Request) {
	s.ensureMeshTables()
	data := PageData{
		Title:        "LoRa Radio",
		ActiveNav:    "mesh",
		SessionToken: s.sessionStart.Format(time.RFC3339),
	}
	s.render(w, r, "mesh.html", data)
}

func (s *Server) handleAPIMeshState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 150
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"messages":       s.listMeshMessages(limit, r.URL.Query().Get("q"), r.URL.Query().Get("thread")),
		"nodes":          s.listMeshNodes(),
		"unread":         s.meshUnreadCount(),
		"outbox_pending": s.meshOutboxPending(),
		"host_radio":     meshHostRadioOnline(),
	})
}

func (s *Server) handleAPIMeshUnread(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unread": s.meshUnreadCount(), "host_radio": meshHostRadioOnline()})
}

func (s *Server) handleAPIMeshMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "message body is required"})
		return
	}
	if len(body) > 2000 {
		body = truncateUTF8Bytes(body, 2000)
	}
	protocol := strings.TrimSpace(r.FormValue("protocol"))
	if protocol == "" {
		protocol = "meshtastic"
	}
	direction := strings.TrimSpace(r.FormValue("direction"))
	if direction != "tx" && direction != "rx" {
		direction = "rx"
	}
	channel := strings.TrimSpace(r.FormValue("channel"))
	if channel == "" {
		channel = "0"
	}
	fromID := strings.TrimSpace(r.FormValue("from_id"))
	fromName := strings.TrimSpace(r.FormValue("from_name"))
	toID := strings.TrimSpace(r.FormValue("to_id"))
	packetID := strings.TrimSpace(r.FormValue("packet_id"))
	status := strings.TrimSpace(r.FormValue("status"))
	if direction == "tx" && status == "" {
		status = "sent"
	}
	if direction == "rx" {
		status = ""
	}
	snr, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("snr")), 64)
	rssi, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("rssi")))

	// Radios replay queued packets after a reconnect; never store the same received packet twice.
	if s.db != nil && direction == "rx" && packetID != "" {
		var exists int
		_ = s.db.QueryRow(`SELECT COUNT(*) FROM mesh_messages WHERE direction = 'rx' AND from_id = ? AND packet_id = ? AND body = ?`, fromID, packetID, body).Scan(&exists)
		if exists > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duplicate": true})
			return
		}
	}

	seq := meshInserts.Add(1)
	id := fmt.Sprintf("mesh-%d-%d", time.Now().UnixNano(), seq)
	now := time.Now().Format(meshTimeLayout)
	isRead := 1
	if direction == "rx" {
		isRead = 0
	}
	if s.db != nil {
		_, err := s.db.Exec(`
			INSERT INTO mesh_messages (id, protocol, direction, channel, from_id, from_name, to_id, body, snr, rssi, packet_id, status, is_read, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, id, protocol, direction, channel, fromID, fromName, toID, body, snr, rssi, packetID, status, isRead, now)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if seq%100 == 0 {
			s.pruneMesh()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"message": MeshMessageView{
			ID: id, Protocol: protocol, Direction: direction, Channel: channel,
			FromID: fromID, FromName: fromName, ToID: toID, Body: body,
			SNR: snr, RSSI: rssi, PacketID: packetID, Status: status,
			Unread: direction == "rx", CreatedAt: now,
		},
	})
}

func (s *Server) handleAPIMeshMessageStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	status := strings.TrimSpace(r.FormValue("status"))
	if status != "acked" && status != "failed" && status != "sent" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "status must be sent, acked, or failed"})
		return
	}
	packetID := strings.TrimSpace(r.FormValue("packet_id"))
	id := strings.TrimSpace(r.FormValue("id"))
	if packetID == "" && id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "packet_id or id is required"})
		return
	}
	var res sql.Result
	var err error
	if id != "" {
		res, err = s.db.Exec(`UPDATE mesh_messages SET status = ? WHERE direction = 'tx' AND id = ?`, status, id)
	} else {
		// Never downgrade an already acked message back to failed/sent.
		res, err = s.db.Exec(`UPDATE mesh_messages SET status = ? WHERE direction = 'tx' AND packet_id = ? AND status != 'acked'`, status, packetID)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	n, _ := res.RowsAffected()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": n})
}

func (s *Server) handleAPIMeshRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	sqlStr := `UPDATE mesh_messages SET is_read = 1 WHERE direction = 'rx' AND is_read = 0`
	var args []any
	if tw, ta := meshThreadWhere(r.FormValue("thread")); tw != "" {
		sqlStr += ` AND ` + tw
		args = ta
	}
	if s.db != nil {
		_, _ = s.db.Exec(sqlStr, args...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unread": s.meshUnreadCount()})
}

func parseOptFloat(raw string) sql.NullFloat64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return sql.NullFloat64{}
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: v, Valid: true}
}

func (s *Server) handleAPIMeshNode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	nodeID := strings.TrimSpace(r.FormValue("node_id"))
	if nodeID == "" || len(nodeID) > 64 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "node_id is required"})
		return
	}
	shortName := truncateUTF8Bytes(strings.TrimSpace(r.FormValue("short_name")), 32)
	longName := truncateUTF8Bytes(strings.TrimSpace(r.FormValue("long_name")), 80)
	hardware := truncateUTF8Bytes(meshHardwareName(r.FormValue("hardware")), 48)
	role := truncateUTF8Bytes(meshRoleName(r.FormValue("role")), 32)
	protocol := strings.TrimSpace(r.FormValue("protocol"))
	if protocol == "" {
		protocol = "meshtastic"
	}
	lat, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lat")), 64)
	lng, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("lng")), 64)
	if lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		lat, lng = 0, 0
	}
	battery := -1
	if bs := strings.TrimSpace(r.FormValue("battery")); bs != "" {
		if v, err := strconv.Atoi(bs); err == nil {
			battery = v
		}
	}
	hops := -1
	if hs := strings.TrimSpace(r.FormValue("hops")); hs != "" {
		if v, err := strconv.Atoi(hs); err == nil && v >= 0 && v <= 15 {
			hops = v
		}
	}
	snr, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("snr")), 64)
	rssi, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("rssi")))
	voltage, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("voltage")), 64)
	temp := parseOptFloat(r.FormValue("temp"))
	hum := parseOptFloat(r.FormValue("humidity"))
	pres := parseOptFloat(r.FormValue("pressure"))
	sensorsJSON := strings.TrimSpace(r.FormValue("sensors_json"))
	if sensorsJSON != "" && s.db != nil {
		var incoming map[string]any
		if json.Unmarshal([]byte(sensorsJSON), &incoming) == nil && len(incoming) > 0 {
			var prevRaw string
			_ = s.db.QueryRow(`SELECT COALESCE(sensors_json, '') FROM mesh_nodes WHERE node_id = ?`, nodeID).Scan(&prevRaw)
			merged := map[string]any{}
			if prevRaw != "" {
				_ = json.Unmarshal([]byte(prevRaw), &merged)
			}
			for k, v := range incoming {
				merged[k] = v
			}
			if b, err := json.Marshal(merged); err == nil {
				sensorsJSON = string(b)
			}
		} else {
			sensorsJSON = ""
		}
	}
	nowTime := time.Now()
	lastHeardTime := nowTime
	if rawLH := strings.TrimSpace(r.FormValue("last_heard")); rawLH != "" {
		if sec, err := strconv.ParseInt(rawLH, 10, 64); err == nil && sec > 1577836800 {
			t := time.Unix(sec, 0).Local()
			if t.After(nowTime) {
				t = nowTime
			}
			lastHeardTime = t
		} else if t, err := time.ParseInLocation(meshTimeLayout, rawLH, time.Local); err == nil {
			if t.After(nowTime) {
				t = nowTime
			}
			lastHeardTime = t
		}
	}
	now := lastHeardTime.Format(meshTimeLayout)

	if s.db != nil {
		_, err := s.db.Exec(`
			INSERT INTO mesh_nodes (node_id, short_name, long_name, hardware, role, protocol, lat, lng, battery, snr, rssi, hops, voltage, temp, humidity, pressure, sensors_json, last_heard)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(node_id) DO UPDATE SET
				short_name   = CASE WHEN excluded.short_name != '' THEN excluded.short_name ELSE mesh_nodes.short_name END,
				long_name    = CASE WHEN excluded.long_name  != '' THEN excluded.long_name  ELSE mesh_nodes.long_name  END,
				hardware     = CASE WHEN excluded.hardware   != '' THEN excluded.hardware   ELSE mesh_nodes.hardware   END,
				role         = CASE WHEN excluded.role       != '' THEN excluded.role       ELSE mesh_nodes.role       END,
				protocol     = excluded.protocol,
				lat          = CASE WHEN excluded.lat != 0 THEN excluded.lat ELSE mesh_nodes.lat END,
				lng          = CASE WHEN excluded.lng != 0 THEN excluded.lng ELSE mesh_nodes.lng END,
				battery      = CASE WHEN excluded.battery >= 0 THEN excluded.battery ELSE mesh_nodes.battery END,
				snr          = CASE WHEN excluded.snr != 0 THEN excluded.snr ELSE mesh_nodes.snr END,
				rssi         = CASE WHEN excluded.rssi != 0 THEN excluded.rssi ELSE mesh_nodes.rssi END,
				hops         = CASE WHEN excluded.hops >= 0 THEN excluded.hops ELSE mesh_nodes.hops END,
				voltage      = CASE WHEN excluded.voltage > 0 THEN excluded.voltage ELSE mesh_nodes.voltage END,
				temp         = CASE WHEN excluded.temp IS NOT NULL THEN excluded.temp ELSE mesh_nodes.temp END,
				humidity     = CASE WHEN excluded.humidity IS NOT NULL THEN excluded.humidity ELSE mesh_nodes.humidity END,
				pressure     = CASE WHEN excluded.pressure IS NOT NULL THEN excluded.pressure ELSE mesh_nodes.pressure END,
				sensors_json = CASE WHEN excluded.sensors_json != '' THEN excluded.sensors_json ELSE mesh_nodes.sensors_json END,
				last_heard   = CASE WHEN excluded.last_heard > mesh_nodes.last_heard THEN excluded.last_heard ELSE mesh_nodes.last_heard END
		`, nodeID, shortName, longName, hardware, role, protocol, lat, lng, battery, snr, rssi, hops, voltage, temp, hum, pres, sensorsJSON, now)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		s.recordMeshHistory(nodeID, now, snr, rssi, battery, hops, lat, lng, voltage, temp, hum, pres)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// recordMeshHistory appends a health sample for a node at most once per meshHistoryMinGap.
func (s *Server) recordMeshHistory(nodeID, now string, snr float64, rssi, battery, hops int, lat, lng, voltage float64, temp, hum, pres sql.NullFloat64) {
	hasData := snr != 0 || rssi != 0 || battery >= 0 || hops >= 0 || lat != 0 || lng != 0 || voltage > 0 || temp.Valid || hum.Valid || pres.Valid
	if !hasData {
		return
	}
	var last string
	_ = s.db.QueryRow(`SELECT COALESCE(MAX(ts), '') FROM mesh_node_history WHERE node_id = ?`, nodeID).Scan(&last)
	if last != "" {
		if t, err := time.ParseInLocation(meshTimeLayout, last, time.Local); err == nil {
			if nt, err2 := time.ParseInLocation(meshTimeLayout, now, time.Local); err2 == nil && nt.Sub(t) < meshHistoryMinGap {
				return
			}
		}
	}
	_, _ = s.db.Exec(`
		INSERT INTO mesh_node_history (node_id, ts, snr, rssi, battery, hops, lat, lng, voltage, temp, humidity, pressure)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, nodeID, now, snr, rssi, battery, hops, lat, lng, voltage, temp, hum, pres)
}

func (s *Server) loadMeshHistory(nodeID string, limit int, since time.Time) []MeshHistoryPoint {
	out := []MeshHistoryPoint{}
	if s.db == nil || nodeID == "" {
		return out
	}
	s.ensureMeshTables()
	if limit <= 0 || limit > 1000 {
		limit = 300
	}
	rows, err := s.db.Query(`
		SELECT ts, snr, rssi, battery, hops, lat, lng, voltage, temp, humidity, pressure
		FROM (
			SELECT * FROM mesh_node_history WHERE node_id = ? AND ts >= ? ORDER BY ts DESC, id DESC LIMIT ?
		) ORDER BY ts ASC, id ASC
	`, nodeID, since.Format(meshTimeLayout), limit)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var p MeshHistoryPoint
		var temp, hum, pres sql.NullFloat64
		if rows.Scan(&p.TS, &p.SNR, &p.RSSI, &p.Battery, &p.Hops, &p.Lat, &p.Lng, &p.Voltage, &temp, &hum, &pres) == nil {
			p.Temp, p.Humidity, p.Pressure = nullFloatPtr(temp), nullFloatPtr(hum), nullFloatPtr(pres)
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) handleAPIMeshNodeHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	days := 7
	if v, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && v > 0 && v <= meshHistoryKeepDays {
		days = v
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	pts := s.loadMeshHistory(strings.TrimSpace(r.URL.Query().Get("node_id")), limit, time.Now().AddDate(0, 0, -days))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "points": pts})
}

// handleAPIMeshGeoJSON returns node points and position trails for the offline /maps viewer.
func (s *Server) handleAPIMeshGeoJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	nodes := s.listMeshNodes()
	features := make([]map[string]any, 0, len(nodes))
	now := time.Now()
	for _, n := range nodes {
		if n.Lat == 0 && n.Lng == 0 {
			continue
		}
		ageMin := -1
		if t, err := time.ParseInLocation(meshTimeLayout, n.LastHeard, time.Local); err == nil {
			ageMin = int(now.Sub(t).Minutes())
			if ageMin < 0 {
				ageMin = 0
			}
		}
		name := n.LongName
		if name == "" {
			name = n.ShortName
		}
		if name == "" {
			name = n.NodeID
		}
		features = append(features, map[string]any{
			"type":     "Feature",
			"geometry": map[string]any{"type": "Point", "coordinates": []float64{n.Lng, n.Lat}},
			"properties": map[string]any{
				"kind": "node", "node_id": n.NodeID, "name": name, "role": n.Role, "battery": n.Battery,
				"snr": n.SNR, "hops": n.Hops, "age_min": ageMin, "last_heard": n.LastHeard,
			},
		})
		pts := s.loadMeshHistory(n.NodeID, 200, now.AddDate(0, 0, -7))
		var coords [][]float64
		for _, p := range pts {
			if p.Lat == 0 && p.Lng == 0 {
				continue
			}
			c := []float64{p.Lng, p.Lat}
			if len(coords) == 0 || coords[len(coords)-1][0] != c[0] || coords[len(coords)-1][1] != c[1] {
				coords = append(coords, c)
			}
		}
		if len(coords) >= 2 {
			features = append(features, map[string]any{
				"type":       "Feature",
				"geometry":   map[string]any{"type": "LineString", "coordinates": coords},
				"properties": map[string]any{"kind": "trail", "node_id": n.NodeID, "name": name},
			})
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{"type": "FeatureCollection", "features": features})
}

func meshByteLimit(protocol string) int {
	switch protocol {
	case "meshtastic":
		return 228
	case "meshcore":
		return 160
	}
	return 200
}

// handleAPIMeshSend queues a message from an admin client for transmission by the host's radio.
func (s *Server) handleAPIMeshSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	body := strings.TrimSpace(r.FormValue("body"))
	protocol := strings.TrimSpace(r.FormValue("protocol"))
	if protocol == "" {
		protocol = "meshtastic"
	}
	if body == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "message body is required"})
		return
	}
	if limit := meshByteLimit(protocol); len([]byte(body)) > limit {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("message is %d bytes; the %s limit is %d bytes", len([]byte(body)), protocol, limit)})
		return
	}
	channel := strings.TrimSpace(r.FormValue("channel"))
	if channel == "" {
		channel = "0"
	}
	to := strings.TrimSpace(r.FormValue("to"))
	if to == "" {
		to = "^all"
	}
	if s.db == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "database unavailable"})
		return
	}
	id := fmt.Sprintf("out-%d-%d", time.Now().UnixNano(), meshInserts.Add(1))
	now := time.Now().Format(meshTimeLayout)
	if _, err := s.db.Exec(`INSERT INTO mesh_outbox (id, protocol, channel, to_id, body, status, requested_by, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		id, protocol, channel, to, body, displayClientIP(clientHostFromReq(r)), now, now); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "host_radio": meshHostRadioOnline()})
}

// handleAPIMeshOutbox is polled by the host browser's radio engine; it records a heartbeat and claims pending sends.
func (s *Server) handleAPIMeshOutbox(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	connected := r.URL.Query().Get("connected") == "1"
	meshMu.Lock()
	meshHostSeen = time.Now()
	meshHostConn = connected
	meshMu.Unlock()
	items := []MeshOutboxItem{}
	if !connected || s.db == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
		return
	}
	_, _ = s.db.Exec(`UPDATE mesh_outbox SET status = 'failed', error = 'expired before the host radio was online', updated_at = ? WHERE status = 'pending' AND created_at < ?`,
		time.Now().Format(meshTimeLayout), time.Now().Add(-meshOutboxTTL).Format(meshTimeLayout))
	var ids []string
	if rows, err := s.db.Query(`SELECT id FROM mesh_outbox WHERE status = 'pending' ORDER BY created_at ASC, rowid ASC LIMIT 5`); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	for _, id := range ids {
		res, err := s.db.Exec(`UPDATE mesh_outbox SET status = 'sending', updated_at = ? WHERE id = ? AND status = 'pending'`, time.Now().Format(meshTimeLayout), id)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		var it MeshOutboxItem
		if err := s.db.QueryRow(`SELECT id, protocol, channel, to_id, body, status, error, created_at FROM mesh_outbox WHERE id = ?`, id).
			Scan(&it.ID, &it.Protocol, &it.Channel, &it.ToID, &it.Body, &it.Status, &it.Error, &it.CreatedAt); err == nil {
			items = append(items, it)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

func (s *Server) handleAPIMeshOutboxAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	id := strings.TrimSpace(r.FormValue("id"))
	status := strings.TrimSpace(r.FormValue("status"))
	if id == "" || (status != "sent" && status != "failed") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "id and status (sent|failed) are required"})
		return
	}
	errMsg := truncateUTF8Bytes(strings.TrimSpace(r.FormValue("error")), 300)
	if s.db != nil {
		_, _ = s.db.Exec(`UPDATE mesh_outbox SET status = ?, error = ?, updated_at = ? WHERE id = ?`, status, errMsg, time.Now().Format(meshTimeLayout), id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// truncateUTF8Bytes trims s to at most max bytes without splitting a multi-byte rune.
func truncateUTF8Bytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// handleAPIMeshExport downloads messages or nodes as CSV/JSON, or nodes + position trails as GPX.
func (s *Server) handleAPIMeshExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	kind := r.URL.Query().Get("kind")
	format := r.URL.Query().Get("format")
	stamp := time.Now().Format("20060102-150405")
	switch {
	case kind == "messages" && (format == "csv" || format == ""):
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="mesh-messages-`+stamp+`.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"time", "direction", "protocol", "channel", "from_id", "from_name", "to_id", "body", "snr", "rssi", "status"})
		msgs := s.listMeshMessages(500, "", "")
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			_ = cw.Write([]string{m.CreatedAt, m.Direction, m.Protocol, m.Channel, csvSafe(m.FromID), csvSafe(m.FromName), csvSafe(m.ToID), csvSafe(m.Body),
				strconv.FormatFloat(m.SNR, 'f', 2, 64), strconv.Itoa(m.RSSI), m.Status})
		}
		cw.Flush()
	case kind == "nodes" && (format == "csv" || format == ""):
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="mesh-nodes-`+stamp+`.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"node_id", "short_name", "long_name", "hardware", "protocol", "lat", "lng", "battery", "snr", "rssi", "hops", "last_heard"})
		for _, n := range s.listMeshNodes() {
			_ = cw.Write([]string{csvSafe(n.NodeID), csvSafe(n.ShortName), csvSafe(n.LongName), csvSafe(n.Hardware), n.Protocol,
				strconv.FormatFloat(n.Lat, 'f', 6, 64), strconv.FormatFloat(n.Lng, 'f', 6, 64), strconv.Itoa(n.Battery),
				strconv.FormatFloat(n.SNR, 'f', 2, 64), strconv.Itoa(n.RSSI), strconv.Itoa(n.Hops), n.LastHeard})
		}
		cw.Flush()
	case format == "json":
		w.Header().Set("Content-Disposition", `attachment; filename="mesh-`+stamp+`.json"`)
		writeJSON(w, http.StatusOK, map[string]any{"messages": s.listMeshMessages(500, "", ""), "nodes": s.listMeshNodes()})
	case kind == "nodes" && format == "gpx":
		w.Header().Set("Content-Type", "application/gpx+xml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="mesh-nodes-`+stamp+`.gpx"`)
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<gpx version="1.1" creator="Ark" xmlns="http://www.topografix.com/GPX/1/1">` + "\n")
		nodes := s.listMeshNodes()
		for _, n := range nodes {
			if n.Lat == 0 && n.Lng == 0 {
				continue
			}
			name := n.LongName
			if name == "" {
				name = n.ShortName
			}
			if name == "" {
				name = n.NodeID
			}
			fmt.Fprintf(&b, "  <wpt lat=\"%.6f\" lon=\"%.6f\"><name>%s</name><desc>%s last heard %s</desc></wpt>\n",
				n.Lat, n.Lng, html.EscapeString(name), html.EscapeString(n.NodeID), html.EscapeString(n.LastHeard))
		}
		for _, n := range nodes {
			pts := s.loadMeshHistory(n.NodeID, 1000, time.Now().AddDate(0, 0, -meshHistoryKeepDays))
			var seg strings.Builder
			count := 0
			for _, p := range pts {
				if p.Lat == 0 && p.Lng == 0 {
					continue
				}
				iso := p.TS
				if t, err := time.ParseInLocation(meshTimeLayout, p.TS, time.Local); err == nil {
					iso = t.UTC().Format("2006-01-02T15:04:05Z")
				}
				fmt.Fprintf(&seg, "      <trkpt lat=\"%.6f\" lon=\"%.6f\"><time>%s</time></trkpt>\n", p.Lat, p.Lng, iso)
				count++
			}
			if count >= 2 {
				name := n.LongName
				if name == "" {
					name = n.NodeID
				}
				fmt.Fprintf(&b, "  <trk><name>%s</name><trkseg>\n%s  </trkseg></trk>\n", html.EscapeString(name), seg.String())
			}
		}
		b.WriteString("</gpx>\n")
		_, _ = w.Write([]byte(b.String()))
	default:
		http.Error(w, "unsupported export; use kind=messages|nodes with format=csv|json|gpx", http.StatusBadRequest)
	}
}

func (s *Server) handleAPIMeshClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	if s.db != nil {
		_, _ = s.db.Exec(`DELETE FROM mesh_messages`)
		_, _ = s.db.Exec(`DELETE FROM mesh_nodes`)
		_, _ = s.db.Exec(`DELETE FROM mesh_node_history`)
		_, _ = s.db.Exec(`DELETE FROM mesh_outbox`)
		_, _ = s.db.Exec(`DELETE FROM mesh_traceroutes`)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) listMeshTraceroutes(limit int) []MeshTracerouteView {
	out := []MeshTracerouteView{}
	if s.db == nil {
		return out
	}
	s.ensureMeshTables()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.Query(`
		SELECT id, protocol, from_id, to_id, route_towards, snr_towards, route_back, snr_back, rtt_ms, created_at
		FROM mesh_traceroutes
		ORDER BY created_at DESC, rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var tr MeshTracerouteView
		var rtS, stS, rbS, sbS string
		if rows.Scan(&tr.ID, &tr.Protocol, &tr.FromID, &tr.ToID, &rtS, &stS, &rbS, &sbS, &tr.RttMs, &tr.CreatedAt) == nil {
			_ = json.Unmarshal([]byte(rtS), &tr.RouteTowards)
			_ = json.Unmarshal([]byte(stS), &tr.SnrTowards)
			_ = json.Unmarshal([]byte(rbS), &tr.RouteBack)
			_ = json.Unmarshal([]byte(sbS), &tr.SnrBack)
			if tr.RouteTowards == nil {
				tr.RouteTowards = []string{}
			}
			if tr.SnrTowards == nil {
				tr.SnrTowards = []float64{}
			}
			if tr.RouteBack == nil {
				tr.RouteBack = []string{}
			}
			if tr.SnrBack == nil {
				tr.SnrBack = []float64{}
			}
			out = append(out, tr)
		}
	}
	return out
}

func (s *Server) buildMeshTopology(localID string, nodes []MeshNodeView, traces []MeshTracerouteView) []MeshTopologyEdge {
	edgeMap := make(map[string]MeshTopologyEdge)
	putEdge := func(from, to string, snr float64, hasSNR bool, kind, proto string) {
		if from == "" || to == "" || from == to {
			return
		}
		key := from + "->" + to
		if existing, ok := edgeMap[key]; ok {
			// Prefer traceroute edges with real SNR over inferred direct edges.
			if existing.Kind != "direct" && kind == "direct" {
				return
			}
			if existing.HasSNR && !hasSNR {
				return
			}
		}
		edgeMap[key] = MeshTopologyEdge{From: from, To: to, SNR: snr, HasSNR: hasSNR, Kind: kind, Protocol: proto}
	}

	// 1. Add hop-by-hop edges from recorded traceroutes (most accurate).
	for i := len(traces) - 1; i >= 0; i-- {
		tr := traces[i]
		fwd := make([]string, 0, len(tr.RouteTowards)+2)
		if tr.FromID != "" {
			fwd = append(fwd, tr.FromID)
		}
		fwd = append(fwd, tr.RouteTowards...)
		if tr.ToID != "" && (len(fwd) == 0 || fwd[len(fwd)-1] != tr.ToID) {
			fwd = append(fwd, tr.ToID)
		}
		for h := 0; h+1 < len(fwd); h++ {
			hasSNR := h < len(tr.SnrTowards) && tr.SnrTowards[h] > -30 && tr.SnrTowards[h] < 30
			snr := 0.0
			if hasSNR {
				snr = tr.SnrTowards[h]
			}
			putEdge(fwd[h], fwd[h+1], snr, hasSNR, "trace_fwd", tr.Protocol)
		}
		if len(tr.RouteBack) > 0 || len(tr.SnrBack) > 0 {
			back := make([]string, 0, len(tr.RouteBack)+2)
			if tr.ToID != "" {
				back = append(back, tr.ToID)
			}
			back = append(back, tr.RouteBack...)
			if tr.FromID != "" && (len(back) == 0 || back[len(back)-1] != tr.FromID) {
				back = append(back, tr.FromID)
			}
			for h := 0; h+1 < len(back); h++ {
				hasSNR := h < len(tr.SnrBack) && tr.SnrBack[h] > -30 && tr.SnrBack[h] < 30
				snr := 0.0
				if hasSNR {
					snr = tr.SnrBack[h]
				}
				putEdge(back[h], back[h+1], snr, hasSNR, "trace_back", tr.Protocol)
			}
		}
	}

	// 2. Add direct-heard links from local node to 0-hop (or directly heard SNR) neighbors.
	if localID != "" {
		for _, n := range nodes {
			if n.NodeID == "" || n.NodeID == localID {
				continue
			}
			if n.Hops == 0 || (n.Hops < 0 && (n.SNR != 0 || n.RSSI != 0)) {
				putEdge(localID, n.NodeID, n.SNR, n.SNR != 0, "direct", n.Protocol)
			}
		}
	}

	out := make([]MeshTopologyEdge, 0, len(edgeMap))
	for _, e := range edgeMap {
		out = append(out, e)
	}
	return out
}

func (s *Server) handleAPIMeshTraceroute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.ensureMeshTables()
	fromID := truncateUTF8Bytes(strings.TrimSpace(r.FormValue("from_id")), 64)
	toID := truncateUTF8Bytes(strings.TrimSpace(r.FormValue("to_id")), 64)
	if toID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "to_id is required"})
		return
	}
	protocol := strings.TrimSpace(r.FormValue("protocol"))
	if protocol == "" {
		protocol = "meshtastic"
	}
	parseStrList := func(raw string) []string {
		var arr []string
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &arr)
		}
		if arr == nil {
			arr = []string{}
		}
		return arr
	}
	parseFloatList := func(raw string) []float64 {
		var arr []float64
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &arr)
		}
		if arr == nil {
			arr = []float64{}
		}
		return arr
	}
	rt := parseStrList(r.FormValue("route_towards"))
	st := parseFloatList(r.FormValue("snr_towards"))
	rb := parseStrList(r.FormValue("route_back"))
	sb := parseFloatList(r.FormValue("snr_back"))
	rttMs, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("rtt_ms")))
	if rttMs < 0 {
		rttMs = 0
	}
	rtB, _ := json.Marshal(rt)
	stB, _ := json.Marshal(st)
	rbB, _ := json.Marshal(rb)
	sbB, _ := json.Marshal(sb)

	id := fmt.Sprintf("tr-%d-%d", time.Now().UnixNano(), meshInserts.Add(1))
	now := time.Now().Format(meshTimeLayout)
	if s.db != nil {
		if _, err := s.db.Exec(`
			INSERT INTO mesh_traceroutes (id, protocol, from_id, to_id, route_towards, snr_towards, route_back, snr_back, rtt_ms, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, id, protocol, fromID, toID, string(rtB), string(stB), string(rbB), string(sbB), rttMs, now); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_, _ = s.db.Exec(`DELETE FROM mesh_traceroutes WHERE rowid NOT IN (SELECT rowid FROM mesh_traceroutes ORDER BY created_at DESC, rowid DESC LIMIT 200)`)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"traceroute": MeshTracerouteView{
			ID: id, Protocol: protocol, FromID: fromID, ToID: toID,
			RouteTowards: rt, SnrTowards: st, RouteBack: rb, SnrBack: sb,
			RttMs: rttMs, CreatedAt: now,
		},
	})
}

func (s *Server) handleAPIMeshTraceroutes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	localID := strings.TrimSpace(r.URL.Query().Get("local_id"))
	nodes := s.listMeshNodes()
	traces := s.listMeshTraceroutes(30)
	edges := s.buildMeshTopology(localID, nodes, traces)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"traceroutes": traces,
		"edges":       edges,
		"nodes":       nodes,
	})
}
