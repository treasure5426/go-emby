package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The plugin host is deliberately small: a manifest, a settings schema and one
// optional capability. Plugins never touch the database themselves, so their
// behaviour stays predictable and unit testable while the host owns writes.

type PluginSetting struct {
	Key     string   `json:"Key"`
	Label   string   `json:"Label"`
	Type    string   `json:"Type"` // text | bool | number | select | secret
	Default string   `json:"Default"`
	Options []string `json:"Options,omitempty"`
	Help    string   `json:"Help,omitempty"`
}

type PluginManifest struct {
	ID          string          `json:"Id"`
	Name        string          `json:"Name"`
	Version     string          `json:"Version"`
	Description string          `json:"Description"`
	Author      string          `json:"Author"`
	Capability  string          `json:"Capability"`
	Settings    []PluginSetting `json:"Settings"`
}

type ScrapeTrack struct {
	Item     string `json:"Item"`
	Disc     int    `json:"Disc"`
	Track    int    `json:"Track"`
	Title    string `json:"Title"`
	Duration int64  `json:"Duration"`
}

type ScrapeRequest struct {
	AlbumID string        `json:"AlbumId"`
	Album   string        `json:"Album"`
	Artist  string        `json:"Artist"`
	Year    int           `json:"Year"`
	Tracks  []ScrapeTrack `json:"Tracks"`
}

type ScrapeResult struct {
	Match      string            `json:"Match"`
	Provider   string            `json:"Provider"`
	Album      string            `json:"Album"`
	Artist     string            `json:"Artist"`
	Year       int               `json:"Year"`
	Genres     []string          `json:"Genres"`
	Cover      []byte            `json:"-"`
	CoverMIME  string            `json:"-"`
	TrackNames map[string]string `json:"TrackNames"`
}

// Plugin is implemented by every bundled plugin.
type Plugin interface {
	Manifest() PluginManifest
	Test(ctx context.Context, cfg map[string]string) error
	Scrape(ctx context.Context, cfg map[string]string, req ScrapeRequest) (ScrapeResult, error)
}

type pluginHost struct {
	mu       sync.RWMutex
	registry map[string]Plugin
}

var pluginRegistry = &pluginHost{registry: map[string]Plugin{}}

// registerPlugin is called from init functions so bundled plugins are always
// discoverable, independent of configuration state.
func registerPlugin(p Plugin) {
	m := p.Manifest()
	pluginRegistry.mu.Lock()
	defer pluginRegistry.mu.Unlock()
	if pluginRegistry.registry == nil {
		pluginRegistry.registry = map[string]Plugin{}
	}
	pluginRegistry.registry[m.ID] = p
}

func pluginByID(id string) (Plugin, PluginManifest, bool) {
	pluginRegistry.mu.RLock()
	defer pluginRegistry.mu.RUnlock()
	p, ok := pluginRegistry.registry[id]
	if !ok {
		return nil, PluginManifest{}, false
	}
	return p, p.Manifest(), true
}

func pluginManifests() []PluginManifest {
	pluginRegistry.mu.RLock()
	defer pluginRegistry.mu.RUnlock()
	out := []PluginManifest{}
	for _, p := range pluginRegistry.registry {
		out = append(out, p.Manifest())
	}
	return out
}

// pluginConfig resolves stored settings over manifest defaults.
func (a *App) pluginConfig(id string) (map[string]string, error) {
	md := map[string]string{}
	if _, m, ok := pluginByID(id); ok {
		for _, s := range m.Settings {
			md[s.Key] = s.Default
		}
	}
	var raw string
	if e := a.db.QueryRow("SELECT config FROM plugins WHERE id=?", id).Scan(&raw); e != nil {
		// No row yet means defaults only.
		return md, nil
	}
	stored := map[string]string{}
	if json.Unmarshal([]byte(raw), &stored) == nil {
		for k, v := range stored {
			if _, known := md[k]; known {
				md[k] = v
			}
		}
	}
	return md, nil
}

func (a *App) pluginEnabled(id string) bool {
	var v int64
	if a.db.QueryRow("SELECT enabled FROM plugins WHERE id=?", id).Scan(&v) != nil {
		return false
	}
	return v != 0
}

// validatePluginConfig rejects unknown keys and coerces values by declared type.
func validatePluginConfig(m PluginManifest, in map[string]string) (map[string]string, error) {
	known := map[string]PluginSetting{}
	for _, s := range m.Settings {
		known[s.Key] = s
	}
	out := map[string]string{}
	for k, v := range in {
		s, ok := known[k]
		if !ok {
			return nil, fmt.Errorf("未知的配置项：%s", k)
		}
		v = strings.TrimSpace(v)
		if len(v) > 512 {
			return nil, fmt.Errorf("%s 过长", s.Label)
		}
		switch s.Type {
		case "bool":
			if v == "" {
				v = "false"
			}
			b, e := strconv.ParseBool(v)
			if e != nil {
				return nil, fmt.Errorf("%s 必须是布尔值", s.Label)
			}
			v = strconv.FormatBool(b)
		case "number":
			if v == "" {
				v = s.Default
			}
			if _, e := strconv.ParseFloat(v, 64); e != nil {
				return nil, fmt.Errorf("%s 必须是数字", s.Label)
			}
		case "select":
			if v == "" {
				v = s.Default
			}
			valid := false
			for _, opt := range s.Options {
				if strings.EqualFold(opt, v) {
					valid = true
					break
				}
			}
			if !valid {
				return nil, fmt.Errorf("%s 取值不在允许范围内", s.Label)
			}
		default:
			if s.Key == "endpoint" && v != "" && !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
				return nil, fmt.Errorf("%s 必须是 http(s) 地址", s.Label)
			}
		}
		out[k] = v
	}
	return out, nil
}

func (a *App) setPluginConfig(id string, enabled *bool, cfg map[string]string) error {
	_, m, ok := pluginByID(id)
	if !ok {
		return errors.New("插件不存在")
	}
	stored, e := a.pluginConfig(id)
	if e != nil {
		return e
	}
	if cfg != nil {
		validated, e := validatePluginConfig(m, cfg)
		if e != nil {
			return e
		}
		for k, v := range validated {
			stored[k] = v
		}
	}
	raw, e := json.Marshal(stored)
	if e != nil {
		return e
	}
	flag := int64(0)
	var current int64
	if a.db.QueryRow("SELECT enabled FROM plugins WHERE id=?", id).Scan(&current) == nil {
		flag = current
	}
	if enabled != nil {
		if *enabled {
			flag = 1
		} else {
			flag = 0
		}
	}
	_, e = a.db.Exec("INSERT INTO plugins(id,enabled,config,updated) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,config=excluded.config,updated=excluded.updated", id, flag, string(raw), time.Now().Unix())
	return e
}

// pluginDTO merges manifest, defaults and stored state for the admin UI.
func (a *App) pluginDTO(id string) M {
	_, m, ok := pluginByID(id)
	if !ok {
		return nil
	}
	cfg, _ := a.pluginConfig(id)
	var updated int64
	a.db.QueryRow("SELECT updated FROM plugins WHERE id=?", id).Scan(&updated)
	values := M{}
	for k, v := range cfg {
		values[k] = v
	}
	return M{"Id": m.ID, "Name": m.Name, "Version": m.Version, "Description": m.Description, "Author": m.Author, "Capability": m.Capability, "Settings": m.Settings, "Enabled": a.pluginEnabled(id), "Config": values, "Updated": updated}
}

func (a *App) pluginList(w http.ResponseWriter, r *http.Request) {
	out := []M{}
	for _, m := range pluginManifests() {
		if dto := a.pluginDTO(m.ID); dto != nil {
			out = append(out, dto)
		}
	}
	respond(w, out)
}

// pluginAdmin dispatches /admin/plugins*; it returns true when handled.
func (a *App) pluginAdmin(w http.ResponseWriter, r *http.Request, u User, p string) bool {
	l := strings.ToLower(strings.TrimRight(p, "/"))
	if l == "/admin/plugins" {
		if r.Method != http.MethodGet {
			fail(w, 405, "GET required")
			return true
		}
		a.pluginList(w, r)
		return true
	}
	parts := strings.Split(strings.Trim(l, "/"), "/")
	if len(parts) < 3 {
		return false
	}
	id := parts[2]
	if _, _, ok := pluginByID(id); !ok {
		fail(w, 404, "插件不存在")
		return true
	}
	if len(parts) == 3 {
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			fail(w, 405, "PUT required")
			return true
		}
		var b struct {
			Enabled *bool
			Config  map[string]string
		}
		if !body(w, r, &b) {
			return true
		}
		if e := a.setPluginConfig(id, b.Enabled, b.Config); e != nil {
			fail(w, 400, e.Error())
			return true
		}
		respond(w, a.pluginDTO(id))
		return true
	}
	switch parts[3] {
	case "test":
		p, _, _ := pluginByID(id)
		cfg, _ := a.pluginConfig(id)
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		if e := p.Test(ctx, cfg); e != nil {
			fail(w, 502, e.Error())
			return true
		}
		respond(w, M{"ok": true})
	case "scrape":
		if r.Method != http.MethodPost {
			fail(w, 405, "POST required")
			return true
		}
		var b struct {
			LibraryId string
			AlbumId   string
			Limit     int
			Force     bool
		}
		if !body(w, r, &b) {
			return true
		}
		if !a.pluginEnabled(id) {
			fail(w, 409, "插件未启用")
			return true
		}
		limit := b.Limit
		if limit <= 0 || limit > 500 {
			limit = 50
		}
		go a.runMusicScrape(id, b.LibraryId, b.AlbumId, limit, b.Force)
		respond(w, M{"queued": true})
	case "status":
		rows, e := a.db.Query(`SELECT s.album,i.name,s.provider,s.status,s.detail,s.updated FROM music_scrape s LEFT JOIN items i ON i.id=s.album ORDER BY s.updated DESC LIMIT 200`)
		if e != nil {
			fail(w, 500, "读取刮削记录失败")
			return true
		}
		defer rows.Close()
		out := []M{}
		for rows.Next() {
			var album, name, provider, status, detail string
			var updated int64
			if rows.Scan(&album, &name, &provider, &status, &detail, &updated) == nil {
				out = append(out, M{"AlbumId": album, "Name": name, "Provider": provider, "Status": status, "Detail": detail, "Updated": updated})
			}
		}
		respond(w, out)
	default:
		fail(w, 404, "未实现此接口")
	}
	return true
}

// applyScrapeResult writes a plugin result back to the catalog. Only fields the
// plugin actually returned are touched, so a partial match cannot blank data.
func (a *App) applyScrapeResult(res ScrapeResult, albumID string, overwriteTitles, overwriteAlbum bool) (int, error) {
	tx, e := a.db.Begin()
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	changed := 0
	if overwriteAlbum && strings.TrimSpace(res.Album) != "" {
		if _, e = tx.Exec("UPDATE items SET name=? WHERE id=?", strings.TrimSpace(res.Album), albumID); e != nil {
			return 0, e
		}
		changed++
	}
	if res.Year > 0 {
		if _, e = tx.Exec("UPDATE items SET year=? WHERE id=?", res.Year, albumID); e != nil {
			return 0, e
		}
	}
	for key, name := range res.TrackNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		var item string
		var disc, track int
		if n, _ := fmt.Sscanf(key, "%d:%d", &disc, &track); n != 2 {
			continue
		}
		if tx.QueryRow("SELECT item FROM music_tracks WHERE album_id=? AND disc=? AND track=? LIMIT 1", albumID, disc, track).Scan(&item) != nil {
			continue
		}
		if overwriteTitles {
			if _, e = tx.Exec("UPDATE music_tracks SET title=? WHERE item=?", name, item); e != nil {
				return 0, e
			}
			if _, e = tx.Exec("UPDATE items SET name=? WHERE id=?", name, item); e != nil {
				return 0, e
			}
			changed++
		}
	}
	if len(res.Genres) > 0 {
		var raw string
		n := sidecar{}
		if tx.QueryRow("SELECT data FROM item_metadata WHERE item=?", albumID).Scan(&raw) == nil {
			json.Unmarshal([]byte(raw), &n)
		}
		n.Genres = res.Genres
		if b, e2 := json.Marshal(n); e2 == nil {
			if _, e = tx.Exec("INSERT INTO item_metadata VALUES(?,?) ON CONFLICT(item) DO UPDATE SET data=excluded.data", albumID, string(b)); e != nil {
				return 0, e
			}
		}
	}
	if e = tx.Commit(); e != nil {
		return 0, e
	}
	if len(res.Cover) > 0 {
		if e := a.saveArtwork(albumID, res.Cover, res.CoverMIME); e == nil {
			changed++
		}
	}
	return changed, nil
}

// runMusicScrape is the goroutine entry point used by the admin API.
func (a *App) runMusicScrape(pluginID, lib, album string, limit int, force bool) {
	a.scrapeAlbums(pluginID, lib, album, limit, force)
}

func (a *App) scrapeAlbums(pluginID, lib, albumID string, limit int, force bool) {
	p, manifest, ok := pluginByID(pluginID)
	if !ok {
		return
	}
	cfg, _ := a.pluginConfig(pluginID)
	job := a.newActivity("scrape", lib, manifest.Name)
	var jobErr error
	defer func() { a.finishActivity(job, jobErr) }()
	where := "kind='MusicAlbum'"
	args := []any{}
	if lib != "" {
		where += " AND lib=?"
		args = append(args, lib)
	}
	if albumID != "" {
		where += " AND id=?"
		args = append(args, albumID)
	}
	if !force && albumID == "" {
		where += " AND NOT EXISTS (SELECT 1 FROM music_scrape s WHERE s.album=items.id AND s.status='ok')"
	}
	args = append(args, limit)
	rows, e := a.db.Query("SELECT id FROM items WHERE "+where+" ORDER BY id LIMIT ?", args...)
	if e != nil {
		jobErr = e
		return
	}
	albums := []string{}
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			albums = append(albums, s)
		}
	}
	rows.Close()
	a.changeActivity(job, func(v *activityEntry) { v.Total = len(albums); v.State = "running" })
	ctx := context.Background()
	for _, id := range albums {
		if a.db == nil {
			return
		}
		a.changeActivity(job, func(v *activityEntry) { v.Current = id })
		res, e := a.scrapeOne(ctx, p, cfg, id)
		if e != nil {
			a.recordScrape(id, manifest.ID, "error", e.Error())
			a.changeActivity(job, func(v *activityEntry) { v.Done++ })
			continue
		}
		a.recordScrape(id, manifest.ID, "ok", res.Match)
		a.changeActivity(job, func(v *activityEntry) { v.Done++ })
	}
}

// scrapeOne builds the request from the catalog and applies the result.
func (a *App) scrapeOne(ctx context.Context, p Plugin, cfg map[string]string, albumID string) (ScrapeResult, error) {
	var res ScrapeResult
	x, e := a.item(albumID)
	if e != nil {
		return res, errors.New("专辑不存在")
	}
	artistName := ""
	if parent, e := a.item(x.Parent); e == nil {
		artistName = parent.Name
	}
	req := ScrapeRequest{AlbumID: albumID, Album: x.Name, Artist: artistName, Year: x.Year}
	rows, e := a.db.Query("SELECT item,disc,track,title,duration FROM music_tracks WHERE album_id=? ORDER BY disc,track", albumID)
	if e != nil {
		return res, e
	}
	for rows.Next() {
		var t ScrapeTrack
		if rows.Scan(&t.Item, &t.Disc, &t.Track, &t.Title, &t.Duration) == nil {
			req.Tracks = append(req.Tracks, t)
		}
	}
	rows.Close()
	if len(req.Tracks) == 0 {
		return res, errors.New("专辑没有曲目")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, e = p.Scrape(ctx, cfg, req)
	if e != nil {
		return res, e
	}
	overwriteTitles := cfg["overwrite_titles"] != "false"
	overwriteAlbum := cfg["overwrite_album"] != "false"
	if _, e = a.applyScrapeResult(res, albumID, overwriteTitles, overwriteAlbum); e != nil {
		return res, e
	}
	return res, nil
}

func (a *App) recordScrape(album, provider, status, detail string) {
	if len(detail) > 480 {
		detail = detail[:480]
	}
	a.db.Exec("INSERT INTO music_scrape(album,provider,status,detail,updated) VALUES(?,?,?,?,?) ON CONFLICT(album) DO UPDATE SET provider=excluded.provider,status=excluded.status,detail=excluded.detail,updated=excluded.updated", album, provider, status, detail, time.Now().Unix())
}
