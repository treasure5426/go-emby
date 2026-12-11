package main

import (
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Music libraries reuse the existing items tree: MusicArtist -> MusicAlbum -> Audio.
// Track level facts that the shared items table has no column for live in
// music_tracks, keyed by item id, mirroring how item_metadata stores sidecars.

const (
	kindArtist = "MusicArtist"
	kindAlbum  = "MusicAlbum"
	kindAudio  = "Audio"
)

type musicTrack struct {
	Item        string
	Title       string
	Artist      string
	AlbumArtist string
	Album       string
	AlbumID     string
	ArtistID    string
	Track       int
	Disc        int
	Duration    int64
	Year        int
	Container   string
	Size        int64
	HasArt      bool
}

func (a *App) musicSchema() error {
	_, e := a.db.Exec(`CREATE TABLE IF NOT EXISTS music_tracks(
 item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
 title TEXT NOT NULL DEFAULT '',artist TEXT NOT NULL DEFAULT '',album_artist TEXT NOT NULL DEFAULT '',
 album TEXT NOT NULL DEFAULT '',album_id TEXT NOT NULL DEFAULT '',artist_id TEXT NOT NULL DEFAULT '',
 track BIGINT NOT NULL DEFAULT 0,disc BIGINT NOT NULL DEFAULT 0,duration BIGINT NOT NULL DEFAULT 0,year BIGINT NOT NULL DEFAULT 0,
 container TEXT NOT NULL DEFAULT '',size BIGINT NOT NULL DEFAULT 0,has_art BIGINT NOT NULL DEFAULT 0,updated BIGINT NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS music_tracks_album ON music_tracks(album_id,disc,track,item);
 CREATE INDEX IF NOT EXISTS music_tracks_artist ON music_tracks(artist_id,album_id);
 CREATE INDEX IF NOT EXISTS music_tracks_name ON music_tracks(title);
 CREATE INDEX IF NOT EXISTS music_tracks_genre ON music_tracks(album_id);
 CREATE TABLE IF NOT EXISTS music_scrape(album TEXT PRIMARY KEY,provider TEXT NOT NULL DEFAULT '',status TEXT NOT NULL DEFAULT '',detail TEXT NOT NULL DEFAULT '',updated BIGINT NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS playlists(id TEXT PRIMARY KEY,name TEXT NOT NULL,user_id TEXT NOT NULL DEFAULT '',created BIGINT NOT NULL DEFAULT 0,updated BIGINT NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS playlist_items(id TEXT PRIMARY KEY,playlist TEXT NOT NULL REFERENCES playlists(id) ON DELETE CASCADE,item TEXT NOT NULL,position BIGINT NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS playlist_items_order ON playlist_items(playlist,position);
 CREATE INDEX IF NOT EXISTS playlist_items_item ON playlist_items(item);
 CREATE TABLE IF NOT EXISTS plugins(id TEXT PRIMARY KEY,enabled BIGINT NOT NULL DEFAULT 0,config TEXT NOT NULL DEFAULT '',updated BIGINT NOT NULL DEFAULT 0);`)
	return e
}

func musicArtistID(lib, name string) string {
	return "ma-" + shortHash("music:artist:"+lib+":"+strings.ToLower(strings.TrimSpace(name)))
}
func musicAlbumID(lib, artist, album string) string {
	return "mb-" + shortHash("music:album:"+lib+":"+strings.ToLower(strings.TrimSpace(artist))+":"+strings.ToLower(strings.TrimSpace(album)))
}
func shortHash(s string) string {
	d := digest(s)
	return d[:32]
}

// releaseID is a stable MusicBrainz style fingerprint used as the plugin cache key.
func releaseID(artist, album string) string {
	h := sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(artist)) + "\x00" + strings.ToLower(strings.TrimSpace(album))))
	return hex.EncodeToString(h[:])
}

// trackTitle returns the display name for an audio file, preferring tags.
func trackTitle(t audioTag, path string) (title, artist string) {
	title, artist = parseMusicName(path)
	if strings.TrimSpace(t.Title) != "" {
		title = strings.TrimSpace(t.Title)
	}
	if strings.TrimSpace(t.Artist) != "" {
		artist = strings.TrimSpace(t.Artist)
	}
	if strings.TrimSpace(title) == "" {
		title = filepath.Base(path)
	}
	return title, artist
}

func (a *App) musicTrackOf(item string) (musicTrack, error) {
	var t musicTrack
	var art int64
	e := a.db.QueryRow(`SELECT item,title,artist,album_artist,album,album_id,artist_id,track,disc,duration,year,container,size,has_art FROM music_tracks WHERE item=?`, item).
		Scan(&t.Item, &t.Title, &t.Artist, &t.AlbumArtist, &t.Album, &t.AlbumID, &t.ArtistID, &t.Track, &t.Disc, &t.Duration, &t.Year, &t.Container, &t.Size, &art)
	t.HasArt = art != 0
	return t, e
}

// saveMusicTrack writes both the shared item row and the music payload.
func (a *App) saveMusicTrack(save func(Item) error, x Item, t musicTrack) error {
	if e := save(x); e != nil {
		return e
	}
	hasArt := int64(0)
	if t.HasArt {
		hasArt = 1
	}
	_, e := a.db.Exec(`INSERT INTO music_tracks(item,title,artist,album_artist,album,album_id,artist_id,track,disc,duration,year,container,size,has_art,updated)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(item) DO UPDATE SET title=excluded.title,artist=excluded.artist,album_artist=excluded.album_artist,album=excluded.album,album_id=excluded.album_id,artist_id=excluded.artist_id,track=excluded.track,disc=excluded.disc,duration=excluded.duration,year=excluded.year,container=excluded.container,size=excluded.size,has_art=excluded.has_art,updated=excluded.updated`,
		t.Item, t.Title, t.Artist, t.AlbumArtist, t.Album, t.AlbumID, t.ArtistID, t.Track, t.Disc, t.Duration, t.Year, t.Container, t.Size, hasArt, time.Now().Unix())
	return e
}

// musicSidecar mirrors the track facts into item_metadata so the existing
// genre trigger, filters and NFO export keep working unchanged.
func (a *App) writeMusicMetadata(item string, n sidecar) error {
	b, e := json.Marshal(n)
	if e != nil {
		return e
	}
	_, e = a.db.Exec("INSERT INTO item_metadata VALUES(?,?) ON CONFLICT(item) DO UPDATE SET data=excluded.data", item, b)
	return e
}

// saveArtwork stores cover bytes in the shared covers table so artwork works
// without writing into a read-only media mount.
func (a *App) saveArtwork(id string, data []byte, mime string) error {
	if len(data) == 0 || len(data) > 5<<20 {
		return errors.New("封面数据无效")
	}
	if !coverMIME(mime) {
		return errors.New("封面格式不受支持")
	}
	a.write.Lock()
	defer a.write.Unlock()
	_, e := a.db.Exec("INSERT INTO covers(id,mime,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET mime=excluded.mime,data=excluded.data", id, mime, data)
	return e
}

// albumCoverFile finds a conventional cover image next to the album files.
func albumCoverFile(files []string) string {
	names := []string{"cover", "folder", "front", "album", "poster"}
	for _, f := range files {
		dir := filepath.Dir(f)
		base := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp"} {
			for _, n := range append([]string{base}, names...) {
				if p := safeImage(filepath.Join(dir, n+ext)); p != "" {
					return p
				}
			}
		}
	}
	return ""
}

// musicScanCache avoids rewriting the same artist/album rows for every track.
type musicScanCache struct {
	albums  map[string]bool
	artists map[string]bool
	covers  map[string]string
}

func newMusicScanCache() *musicScanCache {
	return &musicScanCache{albums: map[string]bool{}, artists: map[string]bool{}, covers: map[string]string{}}
}

// indexMusicFile builds the artist/album/track rows for one audio file.
func (a *App) indexMusicFile(save func(Item) error, cache *musicScanCache, lib, path string, fi os.FileInfo) error {
	ext := strings.ToLower(filepath.Ext(path))
	tag := audioTag{}
	url := ""
	if ext == ".strm" {
		if u, e := readSTRM(path); e == nil {
			url = u
		}
	} else {
		tag = readAudioTags(path)
	}
	title, artist := trackTitle(tag, path)
	albumArtist := strings.TrimSpace(tag.AlbumArtist)
	if albumArtist == "" {
		albumArtist = artist
	}
	albumName := strings.TrimSpace(tag.Album)
	if albumName == "" {
		albumName = filepath.Base(filepath.Dir(path))
		if albumName == "." || albumName == "/" || albumName == "" {
			albumName = "未知专辑"
		}
	}
	if albumArtist == "" {
		albumArtist = "未知艺术家"
	}
	albumID := musicAlbumID(lib, albumArtist, albumName)
	artistID := musicArtistID(lib, albumArtist)
	trackID := shortHash(path)

	if !cache.artists[artistID] {
		cache.artists[artistID] = true
		artistItem := Item{ID: artistID, Lib: lib, Parent: lib, Name: albumArtist, Kind: kindArtist, Path: "music://" + lib + "/artist/" + artistID, Mtime: fi.ModTime().UnixNano()}
		if e := save(artistItem); e != nil {
			return e
		}
		if e := a.writeMusicMetadata(artistID, sidecar{Plot: albumArtist}); e != nil {
			return e
		}
	}
	if !cache.albums[albumID] {
		cache.albums[albumID] = true
		albumItem := Item{ID: albumID, Lib: lib, Parent: artistID, Name: albumName, Kind: kindAlbum, Path: "music://" + lib + "/album/" + albumID, Year: tag.Year, Mtime: fi.ModTime().UnixNano()}
		if p := albumCoverFile([]string{path}); p != "" {
			albumItem.Poster = p
		} else if len(tag.Picture) > 0 {
			if e := a.saveArtwork(albumID, tag.Picture, tag.PictureMIME); e == nil {
				cache.covers[albumID] = tag.PictureMIME
			}
		}
		if e := save(albumItem); e != nil {
			return e
		}
		n := sidecar{Plot: albumArtist + " · " + albumName}
		n.Genres = tag.Genres
		if e := a.writeMusicMetadata(albumID, n); e != nil {
			return e
		}
	}
	// A later track may carry embedded art the first track lacked.
	if len(tag.Picture) > 0 && cache.covers[albumID] == "" {
		if e := a.saveArtwork(albumID, tag.Picture, tag.PictureMIME); e == nil {
			cache.covers[albumID] = tag.PictureMIME
		}
	}

	x := Item{ID: trackID, Lib: lib, Parent: albumID, Name: title, Kind: kindAudio, Path: path, URL: url, Year: tag.Year, Season: tag.Disc, Episode: tag.Track, Mtime: fi.ModTime().UnixNano(), Size: fi.Size()}
	if e := save(x); e != nil {
		return e
	}
	duration := int64(tag.Duration + 0.5)
	t := musicTrack{Item: trackID, Title: title, Artist: artist, AlbumArtist: albumArtist, Album: albumName, AlbumID: albumID, ArtistID: artistID, Track: tag.Track, Disc: tag.Disc, Duration: duration, Year: tag.Year, Container: strings.TrimPrefix(ext, "."), Size: fi.Size(), HasArt: len(tag.Picture) > 0}
	if ext == ".strm" {
		t.Container = strings.TrimPrefix(strings.ToLower(filepath.Ext(strings.Split(url, "?")[0])), ".")
	}
	if e := a.saveMusicTrack(save, x, t); e != nil {
		return e
	}
	n := sidecar{Plot: title}
	n.Genres = tag.Genres
	return a.writeMusicMetadata(trackID, n)
}

// readSTRM returns the first non-comment line of a .strm file.
func readSTRM(path string) (string, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	buf := make([]byte, 65537)
	n, e := f.Read(buf)
	if e != nil && n == 0 {
		return "", e
	}
	for _, line := range strings.Split(strings.TrimPrefix(string(buf[:n]), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line, nil
		}
	}
	return "", errors.New("STRM 为空")
}

// musicVersionSources returns playable sources for an Audio item.
func (a *App) audioSources(x Item, token string) []M {
	t, e := a.musicTrackOf(x.ID)
	if e != nil && e != sql.ErrNoRows {
		return []M{}
	}
	container := t.Container
	if container == "" {
		container = strings.TrimPrefix(strings.ToLower(filepath.Ext(strings.Split(x.URL, "?")[0])), ".")
	}
	if container == "" || len(container) > 5 {
		container = "mp3"
	}
	ticks := t.Duration * 10_000_000
	codec := container
	if codec == "m4a" {
		codec = "aac"
	}
	stream := M{"Type": "Audio", "Index": 0, "Codec": codec, "Channels": 2, "IsExternal": false, "IsDefault": true, "DisplayTitle": strings.ToUpper(codec)}
	if t.Duration > 0 {
		stream["DurationTicks"] = ticks
	}
	protocol := "File"
	remote := false
	if x.URL != "" {
		protocol = "Http"
		remote = true
	}
	return []M{{
		"Id": x.ID, "Name": x.Name, "Path": x.Path, "Protocol": protocol, "Type": "Default",
		"Container": container, "Size": x.Size, "RunTimeTicks": ticks, "Bitrate": 0,
		"IsRemote": remote, "SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false,
		"RequiresOpening": false, "RequiresClosing": false, "AddApiKeyToDirectStreamUrl": false,
		"MediaStreams":    []M{stream},
		"DirectStreamUrl": "/emby/Audio/" + x.ID + "/stream." + container + "?Static=true&api_key=" + url.QueryEscape(token),
	}}
}

// audioStream serves a local audio file with byte-range support, or redirects a
// .strm track to its upstream URL. No transcoding is performed.
func (a *App) audioStream(w http.ResponseWriter, r *http.Request, u User, i string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		fail(w, 405, "GET or HEAD required")
		return
	}
	x, e := a.item(i)
	if e != nil || x.Kind != kindAudio {
		fail(w, 404, "音频不存在")
		return
	}
	if !u.API {
		if e = a.reserve(u, i); e != nil {
			fail(w, 403, e.Error())
			return
		}
		a.logPlayback(r, u, x)
	}
	if x.URL != "" {
		target, e := url.Parse(x.URL)
		if e != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
			fail(w, 422, "仅支持 HTTP/HTTPS 音源")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", target.String())
		w.WriteHeader(http.StatusFound)
		return
	}
	path := audioFilePath(x.Path)
	if path == "" {
		fail(w, 404, "音频文件不可用")
		return
	}
	f, e := os.Open(path)
	if e != nil {
		fail(w, 404, "音频文件不可用")
		return
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil || !fi.Mode().IsRegular() {
		fail(w, 404, "音频文件不可用")
		return
	}
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	w.Header().Set("Content-Type", audioContentType(container))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	// ServeContent handles If-Range/If-Modified-Since and seeks for <audio>.
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), f)
}

// audioFilePath validates a stored audio path against the media allowlist and
// resolves symlinks so a link cannot escape the mounted roots.
func audioFilePath(p string) string {
	real, e := filepath.EvalSymlinks(p)
	if e != nil || !allowedMediaPath(real) {
		return ""
	}
	if !isAudioPath(real) {
		return ""
	}
	return real
}

// audioPlaybackInfo implements the Emby PlaybackInfo contract for audio.
func (a *App) audioPlaybackInfo(w http.ResponseWriter, r *http.Request, u User, i string) {
	x, e := a.item(i)
	if e != nil || x.Kind != kindAudio {
		fail(w, 404, "音频不存在")
		return
	}
	if !u.API {
		if e = a.reserve(u, i); e != nil {
			fail(w, 403, e.Error())
			return
		}
	}
	respond(w, M{"MediaSources": a.audioSources(x, token(r)), "PlaySessionId": id()})
}

// musicCounts backs the Emby Items/Counts contract for music clients.
func (a *App) musicCounts(m M) M {
	for k, v := range map[string]string{"SongCount": kindAudio, "AlbumCount": kindAlbum, "ArtistCount": kindArtist} {
		var n int
		a.db.QueryRow("SELECT count(*) FROM items WHERE kind=?", v).Scan(&n)
		m[k] = n
	}
	return m
}

// musicIDsForAlbum resolves playlist operations that reference an album.
func (a *App) albumTrackIDs(album string) []string {
	rows, e := a.db.Query("SELECT item FROM music_tracks WHERE album_id=? ORDER BY disc,track,item", album)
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

// patchMusicList adds track level fields to list responses in one query.
func (a *App) patchMusicList(out []M, ids []string, positions map[string]int) {
	wanted := []any{}
	for _, id := range ids {
		if _, ok := positions[id]; ok {
			wanted = append(wanted, id)
		}
	}
	if len(wanted) == 0 {
		return
	}
	rows, e := a.db.Query("SELECT item,artist,album,album_id,artist_id,track,disc,duration,container FROM music_tracks WHERE item IN ("+strings.TrimRight(strings.Repeat("?,", len(wanted)), ",")+")", wanted...)
	if e != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var item, artist, album, albumID, artistID, container string
		var track, disc, duration int64
		if rows.Scan(&item, &artist, &album, &albumID, &artistID, &track, &disc, &duration, &container) != nil {
			continue
		}
		i, ok := positions[item]
		if !ok || i >= len(out) {
			continue
		}
		m := out[i]
		m["MediaType"] = "Audio"
		m["Artists"] = []string{artist}
		m["Album"] = album
		m["AlbumId"] = albumID
		m["AlbumArtist"] = albumID
		m["ArtistItems"] = []M{{"Id": artistID, "Name": artist}}
		m["RunTimeTicks"] = duration * 10_000_000
		m["IndexNumber"] = track
		m["ParentIndexNumber"] = disc
		m["Container"] = container
	}
}

// enrichMusic adds music specific fields to the shared item DTO. It is a no-op
// for video kinds, so callers do not need to branch.
func (a *App) enrichMusic(x Item, m M) {
	switch x.Kind {
	case kindAudio:
		t, e := a.musicTrackOf(x.ID)
		if e != nil {
			return
		}
		m["Artists"] = []string{t.Artist}
		m["ArtistItems"] = []M{{"Id": t.ArtistID, "Name": t.Artist}}
		m["Album"] = t.Album
		m["AlbumId"] = t.AlbumID
		m["AlbumArtist"] = t.AlbumArtist
		m["RunTimeTicks"] = t.Duration * 10_000_000
		m["IndexNumber"] = t.Track
		m["ParentIndexNumber"] = t.Disc
		m["Container"] = t.Container
		m["PrimaryImageAspectRatio"] = 1.0
		if t.Year > 0 {
			m["ProductionYear"] = t.Year
		}
		if p := a.imagePath(t.AlbumID, "Primary"); p != "" {
			m["AlbumPrimaryImageTag"] = a.imageTag(t.AlbumID, "Primary", p)
		}
	case kindAlbum:
		var count int
		var duration int64
		a.db.QueryRow("SELECT count(*),COALESCE(sum(duration),0) FROM music_tracks WHERE album_id=?", x.ID).Scan(&count, &duration)
		m["ChildCount"] = count
		m["SongCount"] = count
		m["RunTimeTicks"] = duration * 10_000_000
		m["PrimaryImageAspectRatio"] = 1.0
		m["MediaType"] = "Audio"
		if parent, e := a.item(x.Parent); e == nil {
			m["AlbumArtist"] = parent.Name
			m["AlbumArtists"] = []M{{"Id": parent.ID, "Name": parent.Name}}
		}
	case kindArtist:
		var count int
		a.db.QueryRow("SELECT count(*) FROM items WHERE parent=?", x.ID).Scan(&count)
		m["ChildCount"] = count
		m["AlbumCount"] = count
		m["PrimaryImageAspectRatio"] = 1.0
		m["MediaType"] = "Audio"
	}
}

// musicAlbumSummaries is used by the web client album wall.
func (a *App) musicAlbumSummaries(lib string, limit int) []M {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	args := []any{}
	where := "kind=?"
	args = append(args, kindAlbum)
	if lib != "" {
		where += " AND lib=?"
		args = append(args, lib)
	}
	rows, e := a.db.Query("SELECT "+cols+" FROM items WHERE "+where+" ORDER BY name,id LIMIT ?", append(args, limit)...)
	if e != nil {
		return []M{}
	}
	items := []Item{}
	for rows.Next() {
		x, e := readItem(rows)
		if e != nil {
			break
		}
		items = append(items, x)
	}
	rows.Close()
	out := []M{}
	for _, x := range items {
		var count int
		var duration int64
		a.db.QueryRow("SELECT count(*),COALESCE(sum(duration),0) FROM music_tracks WHERE album_id=?", x.ID).Scan(&count, &duration)
		artistID := x.Parent
		artistName := ""
		if p, e := a.item(artistID); e == nil {
			artistName = p.Name
		}
		m := M{"Id": x.ID, "Name": x.Name, "Type": kindAlbum, "AlbumArtist": artistName, "ArtistId": artistID, "SongCount": count, "RunTimeTicks": duration * 10_000_000, "ProductionYear": x.Year, "ImageTags": M{}, "UserData": M{"Played": false, "IsFavorite": false, "PlaybackPositionTicks": 0}}
		if p := a.imagePath(x.ID, "Primary"); p != "" {
			m["ImageTags"] = M{"Primary": a.imageTag(x.ID, "Primary", p)}
		}
		out = append(out, m)
	}
	return out
}

func coverMIMEOrJPEG(mime string) string {
	if coverMIME(mime) {
		return mime
	}
	return "image/jpeg"
}

func trackOrdinal(track, disc int) string {
	if track <= 0 {
		return ""
	}
	if disc > 1 {
		return fmt.Sprintf("%d-%02d", disc, track)
	}
	return strconv.Itoa(track)
}
