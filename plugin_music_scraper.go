package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// musicScraperPlugin enriches albums from an openly accessible MusicBrainz
// compatible API plus the Cover Art Archive. It needs no API key, and both
// endpoints are configurable so a self hosted mirror can be used instead.

type musicScraperPlugin struct{}

func init() { registerPlugin(musicScraperPlugin{}) }

func (musicScraperPlugin) Manifest() PluginManifest {
	return PluginManifest{
		ID:          "music-metadata",
		Name:        "音乐元数据刮削",
		Version:     "1.0.0",
		Description: "按专辑与艺术家检索 MusicBrainz，回填专辑名、曲名、年份、流派并抓取封面。仅写入数据库，不修改媒体文件。",
		Author:      "go-emby",
		Capability:  "metadata",
		Settings: []PluginSetting{
			{Key: "endpoint", Label: "MusicBrainz 地址", Type: "text", Default: "https://musicbrainz.org", Help: "可填自建镜像，需兼容 /ws/2/release 接口。"},
			{Key: "cover_endpoint", Label: "封面服务地址", Type: "text", Default: "https://coverartarchive.org", Help: "需兼容 /release/{id}/front-500。"},
			{Key: "user_agent", Label: "User-Agent", Type: "text", Default: "go-emby/2026.12 (+https://github.com/dhxjdmd43794/go-emby)"},
			{Key: "min_score", Label: "最低匹配分", Type: "number", Default: "90", Help: "0–100，低于该分数的结果不会被采用。"},
			{Key: "fetch_cover", Label: "抓取封面", Type: "bool", Default: "true"},
			{Key: "overwrite_titles", Label: "覆盖曲名", Type: "bool", Default: "true", Help: "关闭后只补齐曲名，不替换已有标签。"},
			{Key: "overwrite_album", Label: "覆盖专辑名", Type: "bool", Default: "true"},
			{Key: "timeout_seconds", Label: "请求超时（秒）", Type: "number", Default: "20"},
		},
	}
}

func scraperHTTP(cfg map[string]string) *http.Client {
	timeout := 20 * time.Second
	if n, e := strconv.Atoi(cfg["timeout_seconds"]); e == nil && n >= 3 && n <= 120 {
		timeout = time.Duration(n) * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// mbGate spaces requests so the public MusicBrainz rate limit is respected.
var mbGate = struct {
	sync.Mutex
	last time.Time
}{}

func mbWait(ctx context.Context) error {
	mbGate.Lock()
	defer mbGate.Unlock()
	if wait := time.Until(mbGate.last.Add(1100 * time.Millisecond)); wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	mbGate.last = time.Now()
	return nil
}

func scraperGet(ctx context.Context, c *http.Client, cfg map[string]string, raw string) ([]byte, error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if e != nil {
		return nil, e
	}
	ua := strings.TrimSpace(cfg["user_agent"])
	if ua == "" {
		ua = "go-emby/1.0"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")
	res, e := c.Do(req)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, errScraperNotFound
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("上游返回 HTTP %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 4<<20))
}

var errScraperNotFound = errors.New("上游没有匹配结果")

type mbSearchResult struct {
	Releases []struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		Score        int    `json:"score"`
		Date         string `json:"date"`
		ArtistCredit []struct {
			Name string `json:"name"`
		} `json:"artist-credit"`
		Genres []struct {
			Name string `json:"name"`
		} `json:"genres"`
	} `json:"releases"`
}

type mbRelease struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Date   string `json:"date"`
	Genres []struct {
		Name string `json:"name"`
	} `json:"genres"`
	Media []struct {
		Position int `json:"position"`
		Tracks   []struct {
			Position int    `json:"position"`
			Number   string `json:"number"`
			Title    string `json:"title"`
			Length   int64  `json:"length"`
		} `json:"tracks"`
	} `json:"media"`
}

func normalizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	repl := strings.NewReplacer(" ", "", "-", "", "_", "", "(", "", ")", "", "（", "", "）", "", "·", "", ".", "", "'", "", "’", "")
	return repl.Replace(s)
}

func (musicScraperPlugin) Test(ctx context.Context, cfg map[string]string) error {
	base := strings.TrimRight(strings.TrimSpace(cfg["endpoint"]), "/")
	if base == "" {
		return errors.New("未配置 MusicBrainz 地址")
	}
	if err := mbWait(ctx); err != nil {
		return err
	}
	body, e := scraperGet(ctx, scraperHTTP(cfg), cfg, base+"/ws/2/release/?query=release:%22test%22&fmt=json&limit=1")
	if e != nil {
		return e
	}
	var probe mbSearchResult
	if e := json.Unmarshal(body, &probe); e != nil {
		return errors.New("上游返回内容不是有效的 MusicBrainz JSON")
	}
	return nil
}

func (musicScraperPlugin) Scrape(ctx context.Context, cfg map[string]string, req ScrapeRequest) (ScrapeResult, error) {
	var out ScrapeResult
	out.Provider = "MusicBrainz"
	base := strings.TrimRight(strings.TrimSpace(cfg["endpoint"]), "/")
	if base == "" {
		return out, errors.New("未配置 MusicBrainz 地址")
	}
	album := strings.TrimSpace(req.Album)
	artist := strings.TrimSpace(req.Artist)
	if album == "" {
		return out, errors.New("专辑名为空，无法检索")
	}
	query := `release:"` + strings.ReplaceAll(album, `"`, " ") + `"`
	if artist != "" && artist != "未知艺术家" {
		query += ` AND artist:"` + strings.ReplaceAll(artist, `"`, " ") + `"`
	}
	if err := mbWait(ctx); err != nil {
		return out, err
	}
	body, e := scraperGet(ctx, scraperHTTP(cfg), cfg, base+"/ws/2/release/?query="+url.QueryEscape(query)+"&fmt=json&limit=5")
	if e != nil {
		return out, e
	}
	var search mbSearchResult
	if e := json.Unmarshal(body, &search); e != nil {
		return out, errors.New("检索结果解析失败")
	}
	if len(search.Releases) == 0 {
		return out, errScraperNotFound
	}
	minScore := 90
	if n, e := strconv.Atoi(cfg["min_score"]); e == nil && n >= 0 && n <= 100 {
		minScore = n
	}
	best := search.Releases[0]
	bestScore := 0
	want := normalizeName(album)
	for _, r := range search.Releases {
		score := r.Score
		if normalizeName(r.Title) == want {
			score += 100
		}
		if score > bestScore {
			best, bestScore = r, score
		}
	}
	if best.Score < minScore && normalizeName(best.Title) != want {
		return out, fmt.Errorf("未找到可信匹配（最高分 %d）", best.Score)
	}
	out.Match = best.Title + " · " + best.ID

	if err := mbWait(ctx); err != nil {
		return out, err
	}
	body, e = scraperGet(ctx, scraperHTTP(cfg), cfg, base+"/ws/2/release/"+best.ID+"?inc=recordings+artist-credits+genres&fmt=json")
	if e != nil {
		return out, e
	}
	var release mbRelease
	if e := json.Unmarshal(body, &release); e != nil {
		return out, errors.New("专辑详情解析失败")
	}
	out.Album = release.Title
	if len(best.ArtistCredit) > 0 {
		out.Artist = best.ArtistCredit[0].Name
	}
	out.Year = parseYear(release.Date)
	if out.Year == 0 {
		out.Year = parseYear(best.Date)
	}
	for _, g := range release.Genres {
		if n := strings.TrimSpace(g.Name); n != "" {
			out.Genres = append(out.Genres, n)
		}
	}
	out.TrackNames = map[string]string{}
	discNo := 1
	for _, media := range release.Media {
		if media.Position > 0 {
			discNo = media.Position
		} else if len(release.Media) > 1 {
			discNo++
		}
		for i, tr := range media.Tracks {
			trackNo := tr.Position
			if trackNo <= 0 {
				if n, e := strconv.Atoi(strings.TrimSpace(tr.Number)); e == nil {
					trackNo = n
				} else {
					trackNo = i + 1
				}
			}
			if title := strings.TrimSpace(tr.Title); title != "" {
				out.TrackNames[fmt.Sprintf("%d:%d", discNo, trackNo)] = title
			}
		}
	}
	if cfg["fetch_cover"] != "false" {
		if cover, mime, e := fetchCover(ctx, cfg, best.ID); e == nil {
			out.Cover = cover
			out.CoverMIME = mime
		}
	}
	return out, nil
}

func fetchCover(ctx context.Context, cfg map[string]string, releaseID string) ([]byte, string, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg["cover_endpoint"]), "/")
	if base == "" {
		base = "https://coverartarchive.org"
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+"/release/"+releaseID+"/front-500", nil)
	if e != nil {
		return nil, "", e
	}
	if ua := strings.TrimSpace(cfg["user_agent"]); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	res, e := scraperHTTP(cfg).Do(req)
	if e != nil {
		return nil, "", e
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("封面服务返回 HTTP %d", res.StatusCode)
	}
	data, e := io.ReadAll(io.LimitReader(res.Body, 5<<20+1))
	if e != nil {
		return nil, "", e
	}
	if len(data) > 5<<20 {
		return nil, "", errors.New("封面超过 5MB")
	}
	mime := http.DetectContentType(data)
	if !coverMIME(mime) {
		if m := sniffImageMIME(data); coverMIME(m) {
			mime = m
		} else {
			return nil, "", errors.New("封面格式不受支持")
		}
	}
	return data, mime, nil
}
