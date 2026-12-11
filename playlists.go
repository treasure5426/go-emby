package main

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Playlists follow the Emby contract: a Playlist item whose children are
// referenced through playlist_items rows, each with its own entry id so the same
// track can appear more than once.

type playlistEntry struct {
	Entry    string
	Item     string
	Position int
}

func (a *App) playlistName(id string) (string, string, bool) {
	var name, owner string
	if a.db.QueryRow("SELECT name,user_id FROM playlists WHERE id=?", id).Scan(&name, &owner) != nil {
		return "", "", false
	}
	return name, owner, true
}

func (a *App) playlistAllowed(u User, owner string) bool {
	if u.Admin {
		return true
	}
	return owner == "" || owner == u.ID
}

func (a *App) playlistDTO(id string, u User) M {
	name, owner, ok := a.playlistName(id)
	if !ok {
		return nil
	}
	var count int
	var duration int64
	a.db.QueryRow(`SELECT count(*),COALESCE(sum(t.duration),0) FROM playlist_items p LEFT JOIN music_tracks t ON t.item=p.item WHERE p.playlist=?`, id).Scan(&count, &duration)
	m := M{
		"Id": id, "Name": name, "Type": "Playlist", "MediaType": "Audio", "IsFolder": true,
		"ServerId": a.serverID, "SortName": name, "Overview": "", "ChildCount": count,
		"RunTimeTicks": duration * 10_000_000, "ImageTags": M{}, "BackdropImageTags": []string{},
		"CanDelete": u.Admin || owner == u.ID, "CanDownload": false, "LocationType": "Virtual",
		"UserData": M{"Played": false, "IsFavorite": false, "PlaybackPositionTicks": 0},
	}
	// Borrow the first track's album art so playlist rows are not blank.
	var cover string
	if a.db.QueryRow(`SELECT t.album_id FROM playlist_items p JOIN music_tracks t ON t.item=p.item WHERE p.playlist=? ORDER BY p.position LIMIT 1`, id).Scan(&cover) == nil && cover != "" {
		if p := a.imagePath(cover, "Primary"); p != "" {
			m["ImageTags"] = M{"Primary": a.imageTag(cover, "Primary", p)}
		}
	}
	return m
}

func (a *App) playlists(w http.ResponseWriter, r *http.Request, u User) {
	rows, e := a.db.Query("SELECT id FROM playlists WHERE user_id='' OR user_id=? ORDER BY name", u.ID)
	if e != nil {
		fail(w, 500, "歌单查询失败")
		return
	}
	ids := []string{}
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			ids = append(ids, s)
		}
	}
	rows.Close()
	out := []M{}
	for _, id := range ids {
		if m := a.playlistDTO(id, u); m != nil {
			out = append(out, m)
		}
	}
	respond(w, M{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
}

// expandTrackIDs accepts item ids or album ids and returns playable track ids.
func (a *App) expandTrackIDs(ids []string) []string {
	out := []string{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		var kind string
		if a.db.QueryRow("SELECT kind FROM items WHERE id=?", id).Scan(&kind) != nil {
			continue
		}
		if kind == kindAlbum {
			out = append(out, a.albumTrackIDs(id)...)
			continue
		}
		out = append(out, id)
	}
	return out
}

func (a *App) createPlaylist(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	var b struct {
		Name   string
		Ids    []string
		UserId string
	}
	if !body(w, r, &b) {
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || len([]rune(b.Name)) > 128 {
		fail(w, 400, "歌单名称需要 1–128 字")
		return
	}
	if len(b.Ids) > 5000 {
		fail(w, 400, "单次最多添加 5000 首")
		return
	}
	owner := u.ID
	if u.Admin && b.UserId != "" {
		owner = b.UserId
	}
	pid := "pl-" + shortHash(id())
	now := time.Now().Unix()
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "创建歌单失败")
		return
	}
	defer tx.Rollback()
	if _, e = tx.Exec("INSERT INTO playlists(id,name,user_id,created,updated) VALUES(?,?,?,?,?)", pid, b.Name, owner, now, now); e != nil {
		fail(w, 500, "创建歌单失败")
		return
	}
	for i, item := range a.expandTrackIDs(b.Ids) {
		if _, e = tx.Exec("INSERT INTO playlist_items(id,playlist,item,position) VALUES(?,?,?,?)", "pe-"+shortHash(id()), pid, item, i); e != nil {
			fail(w, 500, "创建歌单失败")
			return
		}
	}
	if e = tx.Commit(); e != nil {
		fail(w, 500, "创建歌单失败")
		return
	}
	respond(w, M{"Id": pid})
}

func (a *App) playlistItems(w http.ResponseWriter, r *http.Request, u User, pid string) {
	name, owner, ok := a.playlistName(pid)
	if !ok {
		fail(w, 404, "歌单不存在")
		return
	}
	if !a.playlistAllowed(u, owner) {
		fail(w, 403, "无权限")
		return
	}
	start, _ := strconv.Atoi(q(r, "StartIndex"))
	if start < 0 {
		start = 0
	}
	limit, _ := strconv.Atoi(q(r, "Limit"))
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, e := a.db.Query("SELECT id,item,position FROM playlist_items WHERE playlist=? ORDER BY position,id LIMIT ? OFFSET ?", pid, limit, start)
	if e != nil {
		fail(w, 500, "歌单读取失败")
		return
	}
	entries := []playlistEntry{}
	for rows.Next() {
		var x playlistEntry
		if rows.Scan(&x.Entry, &x.Item, &x.Position) == nil {
			entries = append(entries, x)
		}
	}
	rows.Close()
	items := []M{}
	for _, entry := range entries {
		x, e := a.item(entry.Item)
		if e != nil {
			continue
		}
		m := a.listDTO(x, r, u)
		m["PlaylistItemId"] = entry.Entry
		items = append(items, m)
	}
	var total int
	a.db.QueryRow("SELECT count(*) FROM playlist_items WHERE playlist=?", pid).Scan(&total)
	respond(w, M{"Items": items, "TotalRecordCount": total, "StartIndex": start, "Name": name})
}

func (a *App) addPlaylistItems(w http.ResponseWriter, r *http.Request, u User, pid string) {
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	_, owner, ok := a.playlistName(pid)
	if !ok {
		fail(w, 404, "歌单不存在")
		return
	}
	if !a.playlistAllowed(u, owner) {
		fail(w, 403, "无权限")
		return
	}
	var b struct{ Ids []string }
	if !body(w, r, &b) {
		return
	}
	ids := b.Ids
	if len(ids) == 0 {
		if raw := q(r, "Ids"); raw != "" {
			ids = strings.Split(raw, ",")
		}
	}
	tracks := a.expandTrackIDs(ids)
	if len(tracks) == 0 {
		fail(w, 400, "请选择要添加的歌曲")
		return
	}
	if len(tracks) > 1000 {
		fail(w, 400, "单次最多添加 1000 首")
		return
	}
	var next int
	a.db.QueryRow("SELECT COALESCE(max(position)+1,0) FROM playlist_items WHERE playlist=?", pid).Scan(&next)
	first := ""
	for i, item := range tracks {
		entry := "pe-" + shortHash(id())
		if _, e := a.db.Exec("INSERT INTO playlist_items(id,playlist,item,position) VALUES(?,?,?,?)", entry, pid, item, next+i); e != nil {
			fail(w, 500, "添加失败")
			return
		}
		if i == 0 {
			first = entry
		}
	}
	a.db.Exec("UPDATE playlists SET updated=? WHERE id=?", time.Now().Unix(), pid)
	respond(w, M{"PlaylistItemId": first, "Added": len(tracks)})
}

func (a *App) removePlaylistItems(w http.ResponseWriter, r *http.Request, u User, pid string) {
	_, owner, ok := a.playlistName(pid)
	if !ok {
		fail(w, 404, "歌单不存在")
		return
	}
	if !a.playlistAllowed(u, owner) {
		fail(w, 403, "无权限")
		return
	}
	raw := q(r, "EntryIds")
	if raw == "" {
		raw = q(r, "PlaylistItemIds")
	}
	entries := []string{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			entries = append(entries, s)
		}
	}
	if len(entries) == 0 {
		fail(w, 400, "请选择要移除的条目")
		return
	}
	if len(entries) > 500 {
		fail(w, 400, "单次最多移除 500 首")
		return
	}
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "移除失败")
		return
	}
	defer tx.Rollback()
	for _, entry := range entries {
		if _, e = tx.Exec("DELETE FROM playlist_items WHERE playlist=? AND id=?", pid, entry); e != nil {
			fail(w, 500, "移除失败")
			return
		}
	}
	if e = a.renumberPlaylist(tx, pid); e != nil {
		fail(w, 500, "移除失败")
		return
	}
	if e = tx.Commit(); e != nil {
		fail(w, 500, "移除失败")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// renumberPlaylist closes gaps left by removals while keeping a stable order.
func (a *App) renumberPlaylist(tx *Transaction, pid string) error {
	_, e := tx.Exec(`WITH ordered AS (
 SELECT id,row_number() OVER (ORDER BY position,id)-1 AS n FROM playlist_items WHERE playlist=?)
 UPDATE playlist_items SET position=ordered.n FROM ordered WHERE playlist_items.id=ordered.id`, pid)
	return e
}

func (a *App) movePlaylistItem(w http.ResponseWriter, r *http.Request, u User, pid string, parts []string) {
	_, owner, ok := a.playlistName(pid)
	if !ok {
		fail(w, 404, "歌单不存在")
		return
	}
	if !a.playlistAllowed(u, owner) {
		fail(w, 403, "无权限")
		return
	}
	if len(parts) < 6 {
		fail(w, 400, "参数不完整")
		return
	}
	entry := parts[3]
	target, e := strconv.Atoi(parts[5])
	if e != nil || target < 0 {
		fail(w, 400, "无效的目标位置")
		return
	}
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "移动失败")
		return
	}
	defer tx.Rollback()
	var exists int
	if e = tx.QueryRow("SELECT 1 FROM playlist_items WHERE playlist=? AND id=?", pid, entry).Scan(&exists); e != nil {
		fail(w, 404, "条目不存在")
		return
	}
	// Park the entry above the current maximum, then renumber deterministically.
	var maxPos int
	if e = tx.QueryRow("SELECT COALESCE(max(position),0) FROM playlist_items WHERE playlist=?", pid).Scan(&maxPos); e != nil {
		fail(w, 500, "移动失败")
		return
	}
	if _, e = tx.Exec("UPDATE playlist_items SET position=? WHERE playlist=? AND id=?", maxPos+1, pid, entry); e != nil {
		fail(w, 500, "移动失败")
		return
	}
	if e = placePlaylistEntry(tx, pid, entry, target); e != nil {
		fail(w, 500, "移动失败")
		return
	}
	if e = tx.Commit(); e != nil {
		fail(w, 500, "移动失败")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// placePlaylistEntry inserts the moved entry at the requested index by shifting
// neighbours, then renumbers so positions stay contiguous.
func placePlaylistEntry(t *Transaction, pid, entry string, target int) error {
	if _, e := t.Exec("UPDATE playlist_items SET position=position+1 WHERE playlist=? AND position>=? AND id<>?", pid, target, entry); e != nil {
		return e
	}
	if _, e := t.Exec("UPDATE playlist_items SET position=? WHERE playlist=? AND id=?", target, pid, entry); e != nil {
		return e
	}
	_, e := t.Exec(`WITH ordered AS (
 SELECT id,row_number() OVER (ORDER BY position,id)-1 AS n FROM playlist_items WHERE playlist=?)
 UPDATE playlist_items SET position=ordered.n FROM ordered WHERE playlist_items.id=ordered.id`, pid)
	return e
}

func (a *App) deletePlaylist(w http.ResponseWriter, pid string) {
	if _, e := a.db.Exec("DELETE FROM playlists WHERE id=?", pid); e != nil {
		fail(w, 500, "删除歌单失败")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) renamePlaylist(w http.ResponseWriter, r *http.Request, pid string) {
	var b struct{ Name string }
	if !body(w, r, &b) {
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || len([]rune(b.Name)) > 128 {
		fail(w, 400, "歌单名称需要 1–128 字")
		return
	}
	res, e := a.db.Exec("UPDATE playlists SET name=?,updated=? WHERE id=?", b.Name, time.Now().Unix(), pid)
	if e != nil {
		fail(w, 500, "重命名失败")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		fail(w, 404, "歌单不存在")
		return
	}
	respond(w, M{"ok": true})
}

// playlistRoute dispatches /Playlists* requests. It returns true when handled.
func (a *App) playlistRoute(w http.ResponseWriter, r *http.Request, u User, p string) bool {
	l := strings.ToLower(p)
	if l == "/playlists" {
		if r.Method == http.MethodPost {
			a.createPlaylist(w, r, u)
			return true
		}
		a.playlists(w, r, u)
		return true
	}
	if !strings.HasPrefix(l, "/playlists/") {
		return false
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	pid := parts[1]
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodDelete:
			if _, owner, ok := a.playlistName(pid); ok && a.playlistAllowed(u, owner) {
				a.deletePlaylist(w, pid)
				return true
			}
			fail(w, 404, "歌单不存在")
			return true
		case http.MethodPost:
			a.renamePlaylist(w, r, pid)
			return true
		}
		m := a.playlistDTO(pid, u)
		if m == nil {
			fail(w, 404, "歌单不存在")
			return true
		}
		respond(w, m)
		return true
	}
	switch strings.ToLower(parts[2]) {
	case "items":
		if len(parts) == 3 {
			switch r.Method {
			case http.MethodPost, http.MethodPut:
				a.addPlaylistItems(w, r, u, pid)
			case http.MethodDelete:
				a.removePlaylistItems(w, r, u, pid)
			default:
				a.playlistItems(w, r, u, pid)
			}
			return true
		}
		// /Playlists/{id}/Items/{entry}/Move/{index}
		if len(parts) >= 6 && strings.EqualFold(parts[4], "Move") {
			a.movePlaylistItem(w, r, u, pid, parts)
			return true
		}
	}
	fail(w, 404, "未实现此接口")
	return true
}

// playlistForAudio returns the playlists containing a track, used by the player UI.
func (a *App) playlistsContaining(item string) []string {
	rows, e := a.db.Query("SELECT DISTINCT playlist FROM playlist_items WHERE item=?", item)
	if e != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			out = append(out, s)
		}
	}
	return out
}
