# 架构说明

## 概览

MusicBot-Go 采用插件化架构设计，支持多音乐平台扩展。核心采用分层架构，将 Telegram 传输层、音乐平台 API 调用和数据持久化分离。

## 目录结构

```
MusicBot-Go/
├── main.go                      # 应用程序入口
├── bot/                         # 核心代码
│   ├── app/                     # 应用初始化和依赖注入
│   ├── admincmd/                # 管理员命令框架
│   ├── config/                  # 配置管理 (Viper + INI)
│   ├── db/                      # 数据库层 (SQLite/GORM)
│   │   ├── models.go            # 数据模型定义
│   │   └── repository.go        # 数据访问接口实现
│   ├── download/                # 下载服务 (多线程分片、完整性校验、并发去重)
│   ├── httpproxy/               # HTTP 代理与重试传输
│   ├── i18n/                    # 多语言本地化 (zh/en/ja/ru，TOML 分片)
│   ├── id3/                     # 音频标签写入
│   ├── logger/                  # 日志系统 (slog)
│   ├── lyric/                   # 歌词格式转换 (lrc/qrc/krc/yrc/ttml/ass/srt 等)
│   ├── dynplugin/               # 动态脚本插件加载 (yaegi)
│   ├── platform/                # 平台抽象层
│   │   ├── interface.go         # Platform 核心接口定义
│   │   ├── manager.go           # 平台管理器 (路由和调度)
│   │   ├── registry/            # 平台注册中心
│   │   ├── plugins/             # 插件注册表 (Contribution)
│   │   ├── types.go             # 通用类型定义
│   │   └── quality.go           # 音质处理
│   ├── recognize/               # 识曲服务抽象
│   ├── telegram/                # Telegram Bot 集成
│   │   ├── bot.go               # Bot 实例创建
│   │   └── handler/             # 命令处理器
│   │       ├── music.go         # 音乐下载/发送核心流程 (/music + 关键词回退)
│   │       ├── playlist.go      # 专辑/歌单分页选择与回调处理
│   │       ├── search.go        # 搜索处理
│   │       ├── lyric.go         # 歌词获取
│   │       ├── settings.go      # 用户设置
│   │       ├── recognize.go     # 听歌识曲
│   │       └── router.go        # 路由注册
│   ├── worker/                  # 并发工作池
│   ├── updater/                 # 配置与脚本插件热重载
│   ├── util/                    # 通用工具
│   ├── interfaces.go            # 全局接口定义
│   └── types.go                 # 全局类型定义
└── plugins/                     # 平台插件
    ├── all/                     # 插件聚合 (空白导入，决定编译进哪些平台)
    ├── scripts/                 # 动态脚本插件 (PluginScriptDir, yaegi 解释执行)
    ├── netease/                 # 网易云音乐（含纯 Go 听歌识曲）
    ├── qqmusic/                 # QQ 音乐
    ├── kugou/                   # 酷狗音乐（含概念版扫码登录）
    ├── kuwo/                    # 酷我音乐（多档位实测校验）
    ├── soda/                    # 汽水音乐
    ├── douyin/                  # 抖音原声（仅链接解析）
    ├── bilibili/                # 哔哩哔哩（Dash FLAC / Dolby）
    ├── applemusic/              # Apple Music（Widevine 原生解密 + 可选 FairPlay wrapper）
    ├── youtubemusic/            # YouTube Music（InnerTube）
    └── spotify/                 # Spotify（元数据 + 原生 Widevine 下载）

每个平台插件目录的典型结构：`client.go`（API 客户端）、`platform.go`（Platform
接口实现）、`matcher.go` / `textmatcher.go`（URL / 短链 / 平台特定文本识别）、
`register.go`（注册工厂），按需还有 `recognizer.go`、`refresh.go`（Cookie 续期）、
`account.go`（账号登录）等。
```

## 核心流程

### 1. 应用启动流程

```
main.go
  └─> app.New()                  # 创建应用实例
       └─> app.Start()            # 启动应用
            ├─> 加载配置
            ├─> 初始化数据库
             ├─> 加载插件注册表并注册平台
             ├─> 加载动态脚本插件 (PluginScriptDir)
             ├─> 创建 Telegram Bot
             ├─> 注册命令处理器
             ├─> 按语言注册命令菜单与 Bot 简介 (SetMyCommands)
             ├─> 启动识曲服务（进程内纯 Go，无外部运行时）
             └─> 启动 Bot 轮询
```

### 2. 命令处理流程 (以 /music 为例)

```
Telegram Update
  └─> Router
        ├─> PlaylistHandler.TryHandle()             # 先识别专辑/歌单链接并进入分页选择
        └─> MusicHandler.Handle()
             ├─> 解析文本/URL/关键词（裸数字按关键词处理）
             ├─> PlatformManager.MatchText()/MatchURL()  # 识别链接和平台特定文本
             ├─> (若为关键词) 按默认平台搜索并回退到其他平台
             ├─> Platform.GetTrack()                     # 获取歌曲信息
             ├─> Repository.FindByPlatformTrackID()      # 检查缓存
             ├─> (缓存未命中)
             │    ├─> Platform.GetDownloadInfo()         # 获取下载信息
             │    ├─> DownloadService.Download()         # 下载歌曲
             │    ├─> 处理封面/元数据
             │    └─> Repository.Create()                # 保存缓存
             └─> Bot.SendAudio()                  # 发送给用户
```

### 2.1 专辑/歌单展示流程

```
Telegram Update
  └─> Router
        └─> PlaylistHandler.TryHandle()
             ├─> PlatformManager.MatchPlaylistURL()      # 识别专辑/歌单链接
             ├─> Platform.GetPlaylist()                  # 拉取曲目列表
             ├─> 按 ListPageSize 分页并生成按钮
             └─> 回调翻页/关闭
```

### 3. 平台插件系统

```
Handler
  └─> PlatformManager
        ├─> Plugins Registry (init 注册工厂)
        ├─> Contribution (Platform / ID3 / Recognizer)
        ├─> 动态脚本插件 Meta (name/version/url)
       ├─> Registry.GetPlatform("netease")
       ├─> Registry.MatchText(text)/MatchURL(url)
       └─> Platform Interface
            ├─> GetTrack()
            ├─> GetDownloadInfo()
            ├─> Search()
            ├─> GetLyrics()
            └─> RecognizeAudio()
```

## 关键模块说明

### Platform 抽象层 (`bot/platform/`)

**核心接口**: `Platform`
```go
type Platform interface {
    Name() string

    SupportsDownload() bool
    SupportsSearch() bool
    SupportsLyrics() bool
    SupportsRecognition() bool
    Capabilities() Capabilities

    GetDownloadInfo(ctx context.Context, trackID string, quality Quality) (*DownloadInfo, error)
    Search(ctx context.Context, query string, limit int) ([]Track, error)
    GetLyrics(ctx context.Context, trackID string) (*Lyrics, error)
    RecognizeAudio(ctx context.Context, audioData io.Reader) (*Track, error)
    GetTrack(ctx context.Context, trackID string) (*Track, error)
    GetArtist(ctx context.Context, artistID string) (*Artist, error)
    GetAlbum(ctx context.Context, albumID string) (*Album, error)
    GetPlaylist(ctx context.Context, playlistID string) (*Playlist, error)
}
```

**能力导向设计**:
- 插件可选择性实现功能
- 不支持的功能返回 `ErrUnsupported`
- Handler 自动适配平台能力

**Manager 职责**:
- URL 路由到对应平台
- 平台切换和回退
- 统一错误处理

### 下载服务 (`bot/download/`)

`DownloadService.Download()` 是所有平台落盘音频的统一入口：

- **多线程分片**：文件超过 `MultipartMinSize` 且源支持 Range 时并发分片下载，
  否则回退单线程。声明了 `MaxChunkSize` 的源（如 googlevideo）强制走受限大小的
  Range 分片，不做无 Range 的回退。
- **并发去重**：同一 URL 的并发请求由 inflight 表合并成一次下载，其余调用方复用
  结果（硬链接或拷贝）。
- **完整性校验**：默认要求落盘字节数与平台声明的 `DownloadInfo.Size` **完全相等**，
  防止 CDN 掉包成其他内容。个别平台的 size 元数据本身不准（QQ 音乐部分 FLAC 少报
  15 字节），这类平台在 `DownloadInfo` 上置 `SizeIsAdvisory`，此时只有**短于**声明
  值才算失败，实际长度取服务器返回值。分片内部的 Range 边界由我们自己计算，
  始终精确校验，不受该开关影响。
- **失败语义**：完整性错误不重试（重试只会拿到同样的字节），网络类错误按指数退避
  重试 `MaxRetries` 次。

### 数据层 (`bot/db/`)

**核心接口**: `SongRepository`（由 `bot/db/Repository` 实现）
```go
type SongRepository interface {
    FindByMusicID(ctx context.Context, musicID int) (*SongInfo, error)
    FindByPlatformTrackID(ctx context.Context, platform, trackID, quality string) (*SongInfo, error)
    FindByFileID(ctx context.Context, fileID string) (*SongInfo, error)
    Create(ctx context.Context, song *SongInfo) error
    Update(ctx context.Context, song *SongInfo) error
    Delete(ctx context.Context, musicID int) error
    DeleteAll(ctx context.Context) error
    DeleteByPlatformTrackID(ctx context.Context, platform, trackID, quality string) error
    DeleteAllQualitiesByPlatformTrackID(ctx context.Context, platform, trackID string) error
    Count(ctx context.Context) (int64, error)
    CountByUserID(ctx context.Context, userID int64) (int64, error)
    CountByChatID(ctx context.Context, chatID int64) (int64, error)
    CountByPlatform(ctx context.Context) (map[string]int64, error)
    GetSendCount(ctx context.Context) (int64, error)
    IncrementSendCount(ctx context.Context) error
    Last(ctx context.Context) (*SongInfo, error)
    GetUserSettings(ctx context.Context, userID int64) (*UserSettings, error)
    UpdateUserSettings(ctx context.Context, settings *UserSettings) error
    GetGroupSettings(ctx context.Context, chatID int64) (*GroupSettings, error)
    UpdateGroupSettings(ctx context.Context, settings *GroupSettings) error
}
```

**数据模型**:
- `SongInfoModel`: 歌曲缓存
- `UserSettingsModel`: 用户偏好设置 (默认平台/音质)
- `GroupSettingsModel`: 群聊偏好设置 (默认平台/音质)
- `PluginSettingsModel`: 插件独立设置 (按 `[plugins.<name>]` 维度存储)
- `BotStatModel`: 统计信息（发送次数等）

### Telegram 处理器 (`bot/telegram/handler/`)

**主要处理器**:
- `MusicHandler`: 音乐下载核心逻辑（含 `/music` 与关键词回退、URL 自动识别）
- `SearchHandler`: 搜索功能 (使用用户默认平台)
- `PlaylistHandler`: 专辑/歌单分页选择
- `ArtistHandler`: 艺术家作品集
- `LyricHandler`: 歌词获取与格式切换
- `FavoritesHandler`: 收藏列表（`/fav`）
- `SettingsHandler`: 用户/群聊设置 (平台/音质/歌词格式偏好)
- `RecognizeHandler`: 听歌识曲，支持语音、音乐与音频文件（需 `EnableRecognize`）
- `StatusHandler`: 状态与账号查询
- `CancelHandler`: 取消自己正在进行的下载与发送
- `InlineSearchHandler` / `GuestModeHandler`: Inline 模式与访客模式查询
- 管理类：账号登录 (`/login`)、`/reload`、`/rmcache`、`/wl` 白名单

配套的 `*CallbackHandler`（Playlist / Lyric / Favorite / DownloadQueue /
InlineCollection 等）处理对应的按钮回调。

**设计特点**:
- 每个处理器独立，职责单一
- 通过依赖注入获取 Repository 和 PlatformManager
- 统一错误处理和用户反馈

### 插件实现 (`plugins/netease/`)

**网易云音乐插件结构**:
- `client.go`: HTTP 客户端封装
  - 重试机制 (hashicorp/go-retryablehttp)
  - 熔断保护 (sony/gobreaker)
  - Cookie 管理
- `platform.go`: Platform 接口实现
  - 歌曲信息获取
  - 下载流管理
  - 搜索和歌词
- `matcher.go`: URL 识别
  - 支持多种 URL 格式
  - ID 提取

## 用户设置系统

### 功能
- 用户可设置默认音乐平台
- 用户可设置默认音质 (standard/high/lossless/hires)
- 用户可设置歌词格式 (lrc/qrc/krc/yrc/ttml 等逐字与逐行格式)
- 群聊可设置默认平台/音质（群聊优先级高于用户设置）

### 集成点
 - **SearchHandler**: 使用用户默认平台搜索
 - **MusicHandler**: 使用用户默认音质下载
 - **平台回退**: 搜索失败时自动切换到 `SearchFallbackPlatform`
 - **/music 关键词**: 未匹配链接时执行同样的回退搜索

### 数据库
```sql
CREATE TABLE user_settings (
    id INTEGER PRIMARY KEY,
    user_id INTEGER UNIQUE NOT NULL,
    default_platform TEXT DEFAULT 'netease',
    default_quality TEXT DEFAULT 'hires',
    created_at DATETIME,
    updated_at DATETIME
);
```

```sql
CREATE TABLE group_settings (
    id INTEGER PRIMARY KEY,
    chat_id INTEGER UNIQUE NOT NULL,
    default_platform TEXT DEFAULT 'netease',
    default_quality TEXT DEFAULT 'hires',
    created_at DATETIME,
    updated_at DATETIME
);
```

## 设计原则

### 1. **插件化优先**
- 新平台通过插件方式添加，无需修改核心代码
- 平台能力自声明，Handler 自动适配

### 2. **分层清晰**
- Transport 层 (Telegram) 不直接依赖平台实现
- Platform 层不感知 Telegram 细节
- 数据层独立于业务逻辑

### 3. **容错设计**
- API 调用重试 + 熔断
- 平台回退机制
- 缓存优先，减少 API 压力

### 4. **可测试性**
- 接口驱动设计
- 依赖注入
- 每层独立测试

## 扩展指南

### 添加新平台插件

1. **创建插件目录**: `plugins/<platform>/`
2. **实现 Platform 接口**: 参考 `plugins/netease/platform.go`
3. **实现 URLMatcher** (可选): 用于 URL 识别
4. **注册插件**: 在插件包内注册工厂，并在 `plugins/all` 添加空白导入

详见 [`plugins/README.md`](plugins/README.md)（静态插件）与
[`plugins/scripts/README.md`](plugins/scripts/README.md)（动态脚本插件）。

### 添加新命令

1. 在 `bot/telegram/handler/` 创建新处理器
2. 实现处理逻辑
3. 在 `router.go` 注册命令
4. (可选) 在 `app.go` 的 `botCommandSpecs` 添加命令与描述键，使其进入 Telegram 命令菜单

用户可见文本一律走 i18n catalog，约定见 [`bot/i18n/README.md`](bot/i18n/README.md)。

## 技术栈

- **语言**: Go 1.26.0+
- **Telegram SDK**: github.com/mymmrac/telego
- **数据库**: SQLite (github.com/glebarez/sqlite + GORM)
- **配置**: Viper + INI
- **日志**: slog
- **本地化**: github.com/nicksnyder/go-i18n（TOML 分片，zh/en/ja/ru）
- **HTTP 客户端**: hashicorp/go-retryablehttp
- **熔断器**: sony/gobreaker
- **动态插件**: github.com/traefik/yaegi（解释执行脚本插件）
- **听歌识曲**: NeteaseCloudMusic-Audio-Recognize-Reverse（纯 Go 解码与指纹）
- **DRM**: github.com/iyear/gowidevine（Apple Music / Spotify 的 Widevine 解密）
- **音频处理**: Eyevinn/mp4ff、mewkiz/flac、go-flac、go.senan.xyz/taglib
- **网易云 API**: 网易云私有 EAPI 实现位于 `plugins/netease`

## 注意事项

- **模块路径**: `github.com/liuran001/MusicBot-Go`
- **主分支**: `main`
- **原始项目**: [XiaoMengXinX/Music163bot-Go](https://github.com/XiaoMengXinX/Music163bot-Go)
