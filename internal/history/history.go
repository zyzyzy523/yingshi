// Package history stores playback history, favorites, searches and skip
// settings in the local SQLite database.
package history

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"yingshi/internal/apppaths"
)

const groupKey = "CASE WHEN kind IN ('direct','local') OR trim(title)='' THEN 'id:'||video_id ELSE 'title:'||trim(title) END"

// DBPath is the playback database location.
func DBPath() string { return filepath.Join(apppaths.DataRoot, "data", "playback.sqlite3") }

var (
	databaseOnce sync.Once
	database     *sql.DB
	databaseErr  error
)

// connect returns the process-wide database handle. Opening it once avoids
// re-running schema setup on every history action, and WAL keeps reads from
// waiting on the writes that playback history produces.
func connect() (*sql.DB, error) {
	databaseOnce.Do(func() {
		path := DBPath()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			databaseErr = err
			return
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			databaseErr = err
			return
		}
		db.SetMaxOpenConns(1)
		for _, pragma := range []string{
			`PRAGMA busy_timeout=10000`,
			`PRAGMA journal_mode=WAL`,
			`PRAGMA synchronous=NORMAL`,
		} {
			if _, err := db.Exec(pragma); err != nil {
				db.Close()
				databaseErr = err
				return
			}
		}
		if err := migrate(db); err != nil {
			db.Close()
			databaseErr = err
			return
		}
		database = db
	})
	return database, databaseErr
}

func migrate(db *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS history (
			id TEXT PRIMARY KEY, source TEXT NOT NULL, source_name TEXT NOT NULL,
			video_id TEXT NOT NULL, title TEXT NOT NULL, cover TEXT NOT NULL,
			flag TEXT NOT NULL, episode_id TEXT NOT NULL, episode_key TEXT NOT NULL, episode_name TEXT NOT NULL,
			kind TEXT NOT NULL, mode TEXT NOT NULL, position REAL NOT NULL,
			duration REAL NOT NULL, event_at REAL NOT NULL, updated_at REAL NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS history_recent ON history(updated_at DESC, id)`,
		`CREATE TABLE IF NOT EXISTS playback_settings (
			id TEXT PRIMARY KEY, enabled INTEGER NOT NULL, intro REAL NOT NULL,
			outro REAL NOT NULL, updated_at REAL NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS search_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT, keyword TEXT UNIQUE NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS favorites (
			id TEXT PRIMARY KEY, source TEXT NOT NULL, source_name TEXT NOT NULL,
			video_id TEXT NOT NULL, title TEXT NOT NULL, cover TEXT NOT NULL, updated_at REAL NOT NULL)`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

func length(text string) int { return utf8.RuneCountInString(text) }

func text(record map[string]any, key string) string {
	value, _ := record[key].(string)
	return value
}

func number(record map[string]any, key string) float64 {
	switch typed := record[key].(type) {
	case float64:
		return typed
	case json.Number:
		parsed, _ := typed.Float64()
		return parsed
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case string:
		var parsed float64
		fmt.Sscan(typed, &parsed)
		return parsed
	}
	return 0
}

// pythonJSONArray reproduces Python's json.dumps for a list of strings so
// identifiers stay stable across the Python and Go implementations.
func pythonJSONArray(parts []string, ensureASCII bool) string {
	quoted := make([]string, len(parts))
	for index, part := range parts {
		quoted[index] = pythonJSONString(part, ensureASCII)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func pythonJSONString(value string, ensureASCII bool) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, r := range value {
		switch r {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		case '\b':
			builder.WriteString(`\b`)
		case '\f':
			builder.WriteString(`\f`)
		default:
			if r < 0x20 {
				builder.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else if ensureASCII && r > 0x7e {
				if r > 0xffff {
					value := r - 0x10000
					builder.WriteString(fmt.Sprintf(`\u%04x\u%04x`, 0xd800+(value>>10), 0xdc00+(value&0x3ff)))
				} else {
					builder.WriteString(fmt.Sprintf(`\u%04x`, r))
				}
			} else {
				builder.WriteRune(r)
			}
		}
	}
	builder.WriteByte('"')
	return builder.String()
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func identity(record map[string]any) string {
	episode := text(record, "episode_key")
	if episode == "" {
		episode = text(record, "episode_id")
	}
	parts := []string{text(record, "source"), text(record, "video_id"), text(record, "flag"), episode}
	return digest(pythonJSONArray(parts, false))
}

var historyLimits = map[string]int{
	"source": 120, "source_name": 200, "video_id": 16384, "title": 500,
	"cover": 8192, "flag": 500, "episode_id": 16384, "episode_key": 500, "episode_name": 500,
}

// Save upserts one playback record. Later events win over earlier ones.
func Save(record map[string]any) (map[string]any, error) {
	data := map[string]any{}
	for key, limit := range historyLimits {
		value := text(record, key)
		if _, present := record[key]; present {
			if _, ok := record[key].(string); !ok || length(value) > limit {
				return nil, errors.New("播放历史字段无效：" + key)
			}
		}
		if length(value) > limit {
			return nil, errors.New("播放历史字段无效：" + key)
		}
		data[key] = value
	}
	if data["video_id"] == "" || data["episode_id"] == "" {
		return nil, errors.New("缺少播放历史的影片或集数标识")
	}
	kind := "source"
	if value := text(record, "kind"); value != "" {
		kind = value
	}
	mode := "original"
	if value := text(record, "mode"); value != "" {
		mode = value
	}
	if kind != "source" && kind != "direct" && kind != "embed" && kind != "local" {
		return nil, errors.New("播放历史类型无效")
	}
	if mode != "original" && mode != "compatible" {
		return nil, errors.New("播放模式无效")
	}
	data["kind"] = kind
	data["mode"] = mode
	for _, key := range []string{"position", "duration"} {
		value := number(record, key)
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return nil, errors.New("播放时间无效")
		}
		data[key] = value
	}
	duration := data["duration"].(float64)
	if duration > 0 && data["position"].(float64) > duration {
		data["position"] = duration
	}
	if duration == 0 || kind == "embed" {
		data["position"] = 0.0
		data["duration"] = 0.0
	}
	now := float64(time.Now().UnixNano()) / 1e9
	eventAt := now * 1000
	if _, present := record["event_at"]; present {
		eventAt = number(record, "event_at")
	}
	eventAt /= 1000
	if math.IsNaN(eventAt) || math.IsInf(eventAt, 0) || eventAt < 0 {
		return nil, errors.New("播放历史时间无效")
	}
	if eventAt > now+5 {
		eventAt = now + 5
	}
	data["event_at"] = eventAt
	data["updated_at"] = now
	id := identity(data)
	data["id"] = id
	columns := []string{"source", "source_name", "video_id", "title", "cover", "flag", "episode_id", "episode_key", "episode_name", "kind", "mode", "position", "duration", "event_at", "updated_at", "id"}
	placeholders := make([]string, len(columns))
	assignments := make([]string, 0, len(columns)-1)
	values := make([]any, len(columns))
	for index, column := range columns {
		placeholders[index] = "?"
		values[index] = data[column]
		if column != "id" {
			assignments = append(assignments, column+"=excluded."+column)
		}
	}
	statement := "INSERT INTO history (" + strings.Join(columns, ",") + ") VALUES (" + strings.Join(placeholders, ",") +
		") ON CONFLICT(id) DO UPDATE SET " + strings.Join(assignments, ",") + " WHERE excluded.event_at >= history.event_at"
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(statement, values...); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "id": id}, nil
}

// Listing returns recent playback entries, optionally one per movie group.
func Listing(limit, offset int, grouped, includeLocal bool) (map[string]any, error) {
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, errors.New("历史分页无效")
	}
	filter := ""
	if !includeLocal {
		filter = " WHERE kind <> 'local'"
	}
	query := "SELECT * FROM history" + filter
	if grouped {
		query = "SELECT * FROM (SELECT *,ROW_NUMBER() OVER (PARTITION BY source," + groupKey +
			" ORDER BY event_at DESC,updated_at DESC,id) AS rank FROM history" + filter + ") WHERE rank=1"
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	var total int
	if err := db.QueryRow("SELECT COUNT(*) FROM (" + query + ")").Scan(&total); err != nil {
		return nil, err
	}
	rows, err := db.Query(query+" ORDER BY event_at DESC,updated_at DESC,id LIMIT ? OFFSET ?", limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items, "total": total}, nil
}

// Remove deletes one record, one grouped movie, or everything when key is nil.
func Remove(key *string, grouped bool) (map[string]any, error) {
	db, err := connect()
	if err != nil {
		return nil, err
	}
	var execErr error
	switch {
	case key == nil:
		_, execErr = db.Exec("DELETE FROM history")
	case grouped:
		_, execErr = db.Exec("DELETE FROM history WHERE (source,"+groupKey+") IN (SELECT source,"+groupKey+" FROM history WHERE id=?)", *key)
	default:
		_, execErr = db.Exec("DELETE FROM history WHERE id=?", *key)
	}
	if execErr != nil {
		return nil, execErr
	}
	return map[string]any{"ok": true}, nil
}

// Searches lists, records or clears recent search keywords.
func Searches(keyword *string, clear bool) (map[string]any, error) {
	if keyword != nil {
		trimmed := strings.TrimSpace(*keyword)
		if trimmed == "" || length(trimmed) > 200 {
			return nil, errors.New("搜索词需为 1–200 个字符")
		}
		keyword = &trimmed
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if clear {
		if _, err := db.Exec("DELETE FROM search_history"); err != nil {
			return nil, err
		}
	} else if keyword != nil {
		transaction, err := db.Begin()
		if err != nil {
			return nil, err
		}
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{"DELETE FROM search_history WHERE keyword=?", []any{*keyword}},
			{"INSERT INTO search_history(keyword) VALUES (?)", []any{*keyword}},
			{"DELETE FROM search_history WHERE id NOT IN (SELECT id FROM search_history ORDER BY id DESC LIMIT 20)", nil},
		} {
			if _, err := transaction.Exec(statement.sql, statement.args...); err != nil {
				transaction.Rollback()
				return nil, err
			}
		}
		if err := transaction.Commit(); err != nil {
			return nil, err
		}
	}
	return searchKeywords(db)
}

// RemoveSearch deletes one recent search keyword.
func RemoveSearch(keyword string) (map[string]any, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, errors.New("缺少搜索词")
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("DELETE FROM search_history WHERE keyword=?", keyword); err != nil {
		return nil, err
	}
	return searchKeywords(db)
}

func searchKeywords(db *sql.DB) (map[string]any, error) {
	rows, err := db.Query("SELECT keyword FROM search_history ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []string{}
	for rows.Next() {
		var keyword string
		if err := rows.Scan(&keyword); err != nil {
			return nil, err
		}
		items = append(items, keyword)
	}
	return map[string]any{"items": items}, rows.Err()
}

// FavoriteKey identifies a favorite by source and video id.
func FavoriteKey(source, videoID string) (string, error) {
	if source == "" || length(source) > 120 || videoID == "" || length(videoID) > 16384 {
		return "", errors.New("收藏影片标识无效")
	}
	return digest(pythonJSONArray([]string{source, videoID}, false)), nil
}

// FavoriteStatus reports whether a movie is saved.
func FavoriteStatus(source, videoID string) (map[string]any, error) {
	key, err := FavoriteKey(source, videoID)
	if err != nil {
		return nil, err
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	var found int
	err = db.QueryRow("SELECT 1 FROM favorites WHERE id=?", key).Scan(&found)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	saved := err == nil
	return map[string]any{"id": key, "saved": saved}, nil
}

// SaveFavorite upserts a favorite entry.
func SaveFavorite(record map[string]any) (map[string]any, error) {
	data := map[string]string{}
	for key, limit := range map[string]int{"source": 120, "source_name": 200, "video_id": 16384, "title": 500, "cover": 8192} {
		value := text(record, key)
		if _, present := record[key]; present {
			if _, ok := record[key].(string); !ok || length(value) > limit {
				return nil, errors.New("收藏字段无效：" + key)
			}
		}
		data[key] = value
	}
	key, err := FavoriteKey(data["source"], data["video_id"])
	if err != nil {
		return nil, err
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`INSERT INTO favorites VALUES (?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
		source_name=excluded.source_name,title=excluded.title,cover=excluded.cover,updated_at=excluded.updated_at`,
		key, data["source"], data["source_name"], data["video_id"], data["title"], data["cover"], float64(time.Now().UnixNano())/1e9)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": key, "saved": true}, nil
}

// Favorites lists saved movies.
func Favorites(limit, offset int) (map[string]any, error) {
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, errors.New("收藏分页无效")
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	var total int
	if err := db.QueryRow("SELECT COUNT(*) FROM favorites").Scan(&total); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT * FROM favorites ORDER BY updated_at DESC,id LIMIT ? OFFSET ?", limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanRows(rows)
	if err != nil {
		return nil, err
	}
	return map[string]any{"items": items, "total": total}, nil
}

// RemoveFavorite deletes by identifier.
func RemoveFavorite(key string) (map[string]any, error) {
	if length(key) != 64 {
		return nil, errors.New("收藏标识无效")
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("DELETE FROM favorites WHERE id=?", key); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

// SettingsKey identifies per-movie skip settings.
func SettingsKey(source, videoID string) (string, error) {
	if length(source) > 120 || length(videoID) > 16384 {
		return "", errors.New("播放设置的影片标识无效")
	}
	if videoID == "" {
		return "global", nil
	}
	return digest(pythonJSONArray([]string{source, videoID}, true)), nil
}

// Settings returns global, per-movie and effective skip settings.
func Settings(source, videoID string) (map[string]any, error) {
	key, err := SettingsKey(source, videoID)
	if err != nil {
		return nil, err
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	read := func(id string) (map[string]any, error) {
		var enabled int
		var intro, outro float64
		err := db.QueryRow("SELECT enabled,intro,outro FROM playback_settings WHERE id=?", id).Scan(&enabled, &intro, &outro)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"enabled": enabled != 0, "intro": intro, "outro": outro}, nil
	}
	defaults, err := read("global")
	if err != nil {
		return nil, err
	}
	if defaults == nil {
		defaults = map[string]any{"enabled": true, "intro": 0.0, "outro": 0.0}
	}
	var specific map[string]any
	if key != "global" {
		specific, err = read(key)
		if err != nil {
			return nil, err
		}
	}
	effective := specific
	if effective == nil {
		effective = defaults
	}
	return map[string]any{"global": defaults, "video": specific, "effective": effective}, nil
}

// SaveSettings stores global or per-movie skip settings.
func SaveSettings(record map[string]any) (map[string]any, error) {
	scope := "video"
	if value, ok := record["scope"].(string); ok && value != "" {
		scope = value
	}
	if scope != "global" && scope != "video" {
		return nil, errors.New("播放设置范围无效")
	}
	source, videoID := text(record, "source"), text(record, "video_id")
	if scope == "video" && videoID == "" {
		return nil, errors.New("请先选择影片")
	}
	key := "global"
	if scope == "video" {
		resolved, err := SettingsKey(source, videoID)
		if err != nil {
			return nil, err
		}
		key = resolved
	}
	enabled := true
	if value, present := record["enabled"]; present {
		typed, ok := value.(bool)
		if !ok {
			return nil, errors.New("自动跳过开关无效")
		}
		enabled = typed
	}
	values := []float64{}
	for _, field := range []string{"intro", "outro"} {
		value := number(record, field)
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 3600 {
			return nil, errors.New("片头片尾时长需为 0–3600 秒")
		}
		values = append(values, value)
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`INSERT INTO playback_settings VALUES (?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,intro=excluded.intro,
		outro=excluded.outro,updated_at=excluded.updated_at`,
		key, boolInt(enabled), values[0], values[1], float64(time.Now().UnixNano())/1e9)
	if err != nil {
		return nil, err
	}
	return Settings(source, videoID)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// ResetSettings removes one scope and returns the remaining state.
func ResetSettings(source, videoID string) (map[string]any, error) {
	key, err := SettingsKey(source, videoID)
	if err != nil {
		return nil, err
	}
	db, err := connect()
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("DELETE FROM playback_settings WHERE id=?", key); err != nil {
		return nil, err
	}
	return Settings(source, videoID)
}

func scanRows(rows *sql.Rows) ([]map[string]any, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	items := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		item := map[string]any{}
		for index, column := range columns {
			switch typed := values[index].(type) {
			case []byte:
				item[column] = string(typed)
			default:
				item[column] = typed
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
