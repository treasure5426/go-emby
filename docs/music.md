# 音乐库与元数据刮削插件

本文说明在原有 STRM 影库基础上新增音乐能力的改造方案：数据模型、扫描流程、
播放链路、歌单、插件机制与部署验证。

## 1. 范围与边界

| 项目 | 说明 |
| --- | --- |
| 支持格式 | MP3、M4A/M4B/AAC、FLAC、OGG/Opus、WAV、AIFF、WMA、APE、DSF/DFF，以及 `.strm` 指针 |
| 播放方式 | 直接播放（`/Audio/{id}/stream`），支持 Range 请求；`.strm` 走 302 跳转 |
| 不提供 | 音频转码、HLS、DASH。请求 `/Audio/{id}/universal` 之外的转码端点会返回 400 |
| 元数据来源 | 优先读取文件内嵌标签；插件刮削只写数据库，不修改媒体文件 |
| 封面 | 存 `covers` 表（`BYTEA`），不写入媒体挂载目录 |

## 2. 数据模型

音乐条目复用现有 `items` 表，通过 `kind` 区分三层结构：

```
音乐库(libraries.kind = 'music')
└── MusicArtist   parent = 库 id
    └── MusicAlbum parent = 艺术家 id
        └── Audio   parent = 专辑 id
```

`items` 的 `season` 字段复用为碟号（disc），`episode` 复用为音轨号（track），
因此 `/Items?SortBy=ParentIndexNumber,IndexNumber` 可直接按「碟-轨」排序。

艺术家与专辑使用虚拟路径 `music://{lib}/artist/{id}`、`music://{lib}/album/{id}`，
避免落入媒体路径白名单校验。

新增四张表（`musicSchema()` 启动时幂等创建）：

| 表 | 主键 | 用途 |
| --- | --- | --- |
| `music_tracks` | `item` | 曲目索引：artist/album/album_id/artist_id/track/disc/duration/container/size/has_art |
| `music_scrape` | `album` | 刮削结果状态：provider/status/detail/updated |
| `playlists` | `id` | 歌单：name/user_id |
| `playlist_items` | `entry` | 歌单条目：playlist/item/position |
| `plugins` | `id` | 插件：enabled/config/updated |

## 3. 扫描与索引

`scanner.go` 中原先只接受 `.strm` 的三处判定改为按库类型判断：

```go
accept := func(p string) bool {
    if kind == "music" {
        return isAudioPath(p) || strings.HasSuffix(strings.ToLower(p), ".strm")
    }
    return strings.HasSuffix(strings.ToLower(p), ".strm")
}
```

音乐文件命中后交给 `indexMusicFile`，它完成：

1. `readAudioTags` 解析内嵌标签（零第三方依赖，见 `music_tags.go`）
2. 按「专辑艺术家 + 专辑名」计算稳定的 `album_id`，按艺术家计算 `artist_id`
3. 写入 `items` 的 Artist / Album / Audio 三层行
4. 有内嵌封面时写入 `covers`，并回填 `album.poster`
5. 写入 `music_tracks` 索引行

`snapshot.go` 的清理逻辑同步扩展：`present_media` 收集条件加入音频扩展名，
删除条件加入 `Audio`，并额外清理已无曲目的 `MusicAlbum`/`MusicArtist` 及其封面。

`browsing.go` 的 NFO 索引显式排除音乐类型，避免 sidecar 覆盖内嵌标签：

```sql
AND kind NOT IN ('Audio','MusicAlbum','MusicArtist')
```

## 4. 播放链路

```
GET /emby/Audio/{id}/stream.{ext}?Static=true&api_key=...
  ├─ 本地文件 → http.ServeContent（支持 Range / 拖动进度）
  └─ .strm    → 302 到目标 URL
```

DTO 中 `MediaSources[0]` 的形态：

```json
{
  "Protocol": "File",
  "Container": "flac",
  "SupportsDirectPlay": true,
  "SupportsDirectStream": true,
  "SupportsTranscoding": false,
  "DirectStreamUrl": "/emby/Audio/{id}/stream.flac?Static=true&api_key=..."
}
```

`dto()` 与 `listDTO()` 的 `MediaType` 由硬编码 `"Video"` 改为按 `kind` 返回
`Audio` / `Video`，`IsFolder` 对 `MusicArtist`、`MusicAlbum` 返回 `true`。

## 5. 歌单

实现 Emby Playlist 契约：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/Playlists` | 列出公共歌单与本人歌单 |
| POST | `/Playlists` | 创建，body `{Name, Ids}` |
| GET | `/Playlists/{id}` | 歌单详情 |
| DELETE | `/Playlists/{id}` | 删除 |
| POST | `/Playlists/{id}` | 重命名 |
| GET | `/Playlists/{id}/Items` | 条目列表 |
| POST | `/Playlists/{id}/Items` | 追加，body `{Ids}` |
| DELETE | `/Playlists/{id}/Items` | 移除 |
| POST | `/Playlists/{id}/Items/{entry}/Move/{index}` | 调整顺序 |

每个条目有独立 `entry id`，同一首歌可以重复加入；传入专辑 id 时自动展开为曲目 id。
权限：管理员可操作全部，普通用户仅限自己创建的歌单。

## 6. 插件机制

### 6.1 接口

插件不直接访问数据库，由宿主负责落库：

```go
type Plugin interface {
    Manifest() PluginManifest
    Test(ctx context.Context, cfg map[string]string) error
    Scrape(ctx context.Context, cfg map[string]string, req ScrapeRequest) (ScrapeResult, error)
}
```

`Manifest()` 声明 id、名称、版本、能力类型和配置项；配置项带 `Type`
（`text`/`number`/`bool`/`select`）、`Default`、`Help`，宿主据此生成管理界面并做校验。

### 6.2 注册与存储

```go
func init() { registerPlugin(musicScraperPlugin{}) }
```

插件在编译期注册到 `pluginRegistry`，配置持久化在 `plugins` 表（`enabled` + JSON `config`）。
未写入配置时一律取 Manifest 的默认值，因此「未配置」是正常状态，不需要预置凭据。

### 6.3 内置刮削插件 `music-metadata`

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `endpoint` | `https://musicbrainz.org` | 可换自建镜像，需兼容 `/ws/2/release` |
| `cover_endpoint` | `https://coverartarchive.org` | 需兼容 `/release/{id}/front-500` |
| `user_agent` | `go-emby/...` | 请求标识 |
| `min_score` | `90` | 低于该分数不采用 |
| `fetch_cover` | `true` | 是否抓取封面 |
| `overwrite_titles` | `true` | 是否覆盖已有曲名 |
| `overwrite_album` | `true` | 是否覆盖已有专辑名 |
| `timeout_seconds` | `20` | 单次请求超时 |

匹配策略：艺术家与专辑名归一化后完全相同加 100 分加权；低于 `min_score`
且非完全匹配则拒绝，避免把专辑改错。请求之间强制间隔 1100ms，遵守公共
MusicBrainz 的 1 req/s 限制。

写库采用「只写插件实际返回的字段」策略：部分匹配时不会清空已有数据。

### 6.4 管理接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/admin/plugins` | 插件列表与当前配置 |
| PUT | `/admin/plugins/{id}` | 保存 `{Enabled, Config}` |
| POST | `/admin/plugins/{id}/test` | 连通性测试（25s 超时） |
| POST | `/admin/plugins/{id}/scrape` | 触发刮削，body `{LibraryId, AlbumId, Limit, Force}`，异步执行 |
| GET | `/admin/plugins/{id}/status` | 最近 200 条刮削结果 |

刮削在写锁之外执行（`admin()` 中提前分流），慢速上游不会阻塞其它管理请求。

## 7. 前端

`web/index.html` 在原有单文件 SPA 之后追加独立模块，不修改既有函数：

- 通过 `CollectionType === 'music'` 识别音乐库，包装 `loadWall` 改为渲染专辑墙
- 专辑详情弹窗按「碟-轨」排序，支持播放全部与加入歌单
- 底部播放器基于原生 `Audio`，含进度拖动、上一首/下一首、空格暂停
- 库类型查询失败时不缓存，避免一次网络抖动导致音乐入口长期失效

## 8. 部署与验证

镜像由 `.github/workflows/build.yml` 构建：先交叉编译 `linux/amd64` 二进制并上传
artifact，再用 `Dockerfile` 构建多阶段镜像推送到 GHCR。

```bash
# 拉取
docker pull ghcr.io/treasure5426/go-emby:latest

# 更新现有部署
cd /path/to/compose
docker compose pull && docker compose up -d
```

创建音乐库：后台「媒体库」→ 新增，类型选 `music`，指向音频目录后扫描。

验证清单：

```bash
# 1. 服务在线
curl -s http://<host>:8097/health

# 2. 音乐库已建
curl -s -H "X-Emby-Token: <token>" "http://<host>:8097/emby/Users/<uid>/Views"

# 3. 专辑列表（应返回 MusicAlbum）
curl -s -H "X-Emby-Token: <token>" \
  "http://<host>:8097/emby/Items?ParentId=<libId>&Recursive=true&IncludeItemTypes=MusicAlbum"

# 4. 曲目列表（按碟-轨排序）
curl -s -H "X-Emby-Token: <token>" \
  "http://<host>:8097/emby/Items?ParentId=<albumId>&IncludeItemTypes=Audio&SortBy=ParentIndexNumber,IndexNumber"

# 5. 直连播放（应返回 200 或 206，带 Content-Range）
curl -sI -H "X-Emby-Token: <token>" \
  "http://<host>:8097/emby/Audio/<trackId>/stream.flac?Static=true"

# 6. 插件列表
curl -s -H "X-Emby-Token: <adminToken>" "http://<host>:8097/admin/plugins"
```

## 9. 已知限制

- 不提供音频转码：客户端必须能解码原格式（FLAC/Opus 在部分老客户端上可能无法播放）
- 不支持 CUE 分轨：整轨文件按单曲索引
- 不支持多碟目录自动合并：碟号取自标签，缺失时统一为 1
- 刮削依赖外部公共接口，网络不可达时需配置镜像或关闭插件
