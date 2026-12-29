export interface User { id: number; email: string; name: string; role: 'admin' | 'member'; created_at: string }
export interface APIToken { id: number; name: string; prefix: string; last_used_at: string | null; created_at: string }

/** A film, show, season, episode or person in the library (the API's view of a Jellyfin item). */
export interface Title {
  id: string; type: 'movie' | 'series' | 'season' | 'episode' | 'person' | 'collection' | string; name: string; original?: string
  year?: number; end_year?: number; premiere?: string; added?: string; status?: string; rating?: string; score?: number; critics?: number
  runtime?: number; overview?: string; tagline?: string; genres?: string[]; studio?: string
  series_id?: string; series_name?: string; season_id?: string; season?: number; episode?: number; episode_end?: number; child_count?: number; missing?: boolean
  poster?: string; backdrop?: string; thumb?: string; logo?: string; aspect?: number; tmdb?: string; imdb?: string; tvdb?: string
  played: boolean; favorite: boolean; position?: number; progress?: number; unplayed?: number; last_played?: string
  video?: string; audio?: string; trailer?: string; people?: Cast[]; leaving?: string; playable: boolean
}
export interface Cast { id: string; name: string; role?: string; kind: string; photo?: string }

export interface SyncState { watermark: string; backfilled: boolean; synced_at: string; error: string }

export interface WatchlistItem { id: number; media_type: 'movie' | 'tv'; item_id: string; tmdb_id: number; title: string; year: number; poster: string; note: string; added_at: string; library?: Title; request?: string }
export interface Request {
  id: number; seerr_id: number; media_type: 'movie' | 'tv'; tmdb_id: number; title: string; year: number; poster: string; seasons: string
  status: 'pending' | 'approved' | 'declined' | 'processing' | 'partial' | 'available' | 'failed'; jellyfin_id: string; notified: boolean; arrived_at: string; created_at: string; updated_at: string
}

export interface Home {
  not_connected?: string
  continue?: Title[]; next_up?: Title[]; latest_movies?: Title[]; latest_shows?: Title[]; picks?: Title[]
  because?: { title: string; id: string; items: Title[] }; watchlist?: WatchlistItem[]; arrived?: Request[]; leaving?: Title[]
  today?: { titles: number; seconds: number }; sync?: SyncState
}

export interface Watch {
  id: number; item_id: string; kind: 'movie' | 'episode'; title: string; series_id: string; series: string; season: number; episode: number; year: number
  genres: string[]; runtime: number; watched_at: string; day: string; position: number; seconds: number; completed: boolean; source: string; device: string; tmdb: string
  poster: string; thumb: string
}
export interface CountRow { key: string; name: string; count: number; seconds: number; image?: string }
export interface Stats {
  range: string; from: string; to: string; days_active: number
  totals: { titles: number; movies: number; episodes: number; seconds: number; movie_seconds: number; episode_seconds: number; completed: number }
  series: { key: string; label: string; seconds: number }[]; top_shows: CountRow[]; top_genres: CountRow[]; weekday: number[]; hours: number[]
  streak: { longest: number; current: number }
}

export interface Found { media_type: 'movie' | 'tv'; tmdb_id: number; title: string; year?: number; date?: string; overview?: string; poster?: string; backdrop?: string; score?: number; status: '' | 'pending' | 'processing' | 'partial' | 'available'; jellyfin_id?: string }
export interface FoundDetail {
  title: Found; tagline?: string; runtime?: number; genres: string[]; seasons: { number: number; name: string; episodes: number; air_date?: string; status: string }[]
  cast: Cast[]; trailer?: string; request?: Request; seerr_url: string
}

export interface Upcoming {
  kind: 'episode' | 'movie'; at: string; date: string; title: string; series?: string; season?: number; episode?: number; release?: 'cinema' | 'digital' | 'physical'
  has_file: boolean; poster?: string; tmdb?: number; tvdb?: number; library_id?: string; mine: boolean
}

export interface StreamInfo { index: number; label: string; lang: string; codec: string; channels?: number; default?: boolean; forced?: boolean; external?: boolean; text: boolean; url?: string; offset_ms?: number; file?: boolean }
export interface PlayInfo {
  session: string; media_source: string; method: 'DirectPlay' | 'Transcode'; url: string; hls: boolean; start: number; runtime: number; title: Title
  audio: StreamInfo[]; audio_index: number; subtitles: StreamInfo[]; subtitle_index: number; burned: boolean
  chapters: { name: string; start: number }[]; segments: { type: string; start: number; end: number }[]
  trickplay?: { width: number; height: number; tile_w: number; tile_h: number; count: number; interval: number; url: string; query: string }
  next?: Title; prev?: Title; subtitles_tool?: string
}

export interface HWAccelStatus {
  requested: string; active: string; available: string[]; detail: string
  render_device?: string; has_tonemap: boolean; ffmpeg_found: boolean; ffmpeg_version?: string
}

export interface NativeSource {
  id: string; name: string; kind: 'movie' | 'series'; path: string; enabled: boolean
  item_count: number; last_scan: string; last_error: string; created_at: string
}

export interface NativeSourcesResponse {
  movies: { name: string; path: string; count: number; last_scan: string; last_error: string }
  shows: { name: string; path: string; count: number; episodes: number; last_scan: string; last_error: string }
  scanning: boolean
  sources: NativeSource[]
}

export interface Connection {
  mode: 'native' | 'core' | 'direct' | 'bundled' | 'off'; connected: boolean; message?: string; via?: 'native' | 'direct' | 'key' | 'core' | 'bundled'; api_key?: boolean; account?: string; admin?: boolean
  bundled: boolean; bundled_admin?: { user: string; password: string }
  native?: boolean; driver?: string; movies_dir?: string; shows_dir?: string
  native_scan?: { scanning: boolean; last_scan: string; error: string }
  native_analyze?: { running: boolean; message: string; trickplay_ready: number; intros_detected: number; outros_detected: number }
  hwaccel?: HWAccelStatus
  server_name?: string; server_version?: string; public_url?: string; username?: string; custom_url?: string; server_url: boolean; quick_connect?: boolean
  core: boolean; core_configured: boolean; counts?: { MovieCount: number; SeriesCount: number; EpisodeCount: number }; sync: SyncState; syncing: boolean
}

export interface Settings {
  core_configured: boolean; core_registered?: boolean; title: string; date_format: string; time_format: string
  quality: string; audio_lang: string; subtitle_lang: string; subtitle_mode: 'auto' | 'always' | 'forced' | 'off'; subtitle_size: 's' | 'm' | 'l' | 'xl'
  autoplay_next: boolean; skip_intro: 'button' | 'auto' | 'off'; completion: number; history_all: boolean; upcoming_scope: 'mine' | 'all'
  notify_url: string; notify_format: string; notify_available: boolean; notify_weekly: boolean; notify_leaving: boolean; notify_configured: boolean
  ai_provider: 'auto' | 'pocket' | 'openai'; ai_pocket_model: string; openai_api_key: string; openai_model: string; openai_base_url: string
  setup_complete: boolean; base_url: string; jellyfin_url: boolean; jellyfin_public_url: string; requests: boolean; upcoming: boolean; seerr_link: string; leaving?: number
  seerr_url?: string; seerr_public_url?: string; seerr_key?: string; sonarr_url?: string; sonarr_key?: string; radarr_url?: string; radarr_key?: string; subtitles_url?: string
  subtitles_mode?: '' | 'core' | 'direct' | 'off'; seerr_mode?: string; sonarr_mode?: string; radarr_mode?: string; subtitles_api_url?: string; subtitles_token?: string; subtitles_mode_effective?: string; cleanup_manual_days?: number
  tmdb_api_key?: string; hwaccel?: string
}

export interface CleanupCondition { field: string; op: string; value: string }
export interface CleanupRule {
  id: number; name: string; target: 'movie' | 'series' | 'season'; match: 'all' | 'any'; conditions: CleanupCondition[]; protect: string[]
  grace_days: number; action: 'delete' | 'unmonitor'; exclude_lists: boolean; clear_request: boolean; active: boolean
  last_run_at?: string; last_matched?: number; last_error?: string; reason?: string
}
export interface CleanupRun { at: string; matched: number; added: number; removed: number; failed: number; freed: number; people: number; error?: string; notes?: string[]; seconds: number }
export interface CleanupOverview {
  rules: CleanupRule[]; keeps: { item_id: string; kind: string; title: string; user_id: number; by: string; created_at: string }[]
  log: { id: number; at: string; item_id: string; kind: string; title: string; rule: string; action: string; via: string; size: number; ok: boolean; detail: string }[]
  last: CleanupRun | null; running: boolean; every_hours: number
  settings: { manual_days: number; keep: 'anyone' | 'admins' }; services: { radarr: boolean; sonarr: boolean; seerr: boolean }; setup_url?: string
}
export interface CleanupHit { id: string; title: string; kind: string; size: number; poster?: string; protected?: string }
export interface CleanupPreview { matches: CleanupHit[]; protected: CleanupHit[]; size: number; people: number; reason: string; notes: string[] }
export interface LeavingEntry { title: Title; reason: string; rule?: string; manual: boolean; size: number; remove_on: string; error?: string }
