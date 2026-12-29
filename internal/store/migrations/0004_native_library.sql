-- Built-in Pocket library engine: media folders, scanned films/shows/seasons/episodes,
-- cast & crew, and strictly per-person watch state (resume points, watched marks, favourites).

CREATE TABLE native_sources (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  kind       TEXT NOT NULL DEFAULT 'movie', -- movie | series
  path       TEXT NOT NULL UNIQUE,
  enabled    INTEGER NOT NULL DEFAULT 1,
  item_count INTEGER NOT NULL DEFAULT 0,
  last_scan  TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);

CREATE TABLE native_items (
  id               TEXT PRIMARY KEY,
  source_id        TEXT NOT NULL DEFAULT '',
  type             TEXT NOT NULL,                 -- Movie | Series | Season | Episode
  path             TEXT NOT NULL DEFAULT '',      -- file path (Movie/Episode) or folder path (Series/Season)
  rel_path         TEXT NOT NULL DEFAULT '',
  file_size        INTEGER NOT NULL DEFAULT 0,
  mod_time         INTEGER NOT NULL DEFAULT 0,
  name             TEXT NOT NULL DEFAULT '',
  original_title   TEXT NOT NULL DEFAULT '',
  sort_name        TEXT NOT NULL DEFAULT '',
  year             INTEGER NOT NULL DEFAULT 0,
  premiere_date    TEXT NOT NULL DEFAULT '',
  end_date         TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL DEFAULT '',
  official_rating  TEXT NOT NULL DEFAULT '',
  community_rating REAL NOT NULL DEFAULT 0,
  critic_rating    REAL NOT NULL DEFAULT 0,
  runtime_ticks    INTEGER NOT NULL DEFAULT 0,
  overview         TEXT NOT NULL DEFAULT '',
  tagline          TEXT NOT NULL DEFAULT '',
  genres           TEXT NOT NULL DEFAULT '',      -- '|Action|Sci-Fi|'
  studio           TEXT NOT NULL DEFAULT '',
  series_id        TEXT NOT NULL DEFAULT '',
  series_name      TEXT NOT NULL DEFAULT '',
  season_id        TEXT NOT NULL DEFAULT '',
  season_num       INTEGER,
  episode_num      INTEGER,
  episode_end      INTEGER,
  tmdb_id          TEXT NOT NULL DEFAULT '',
  imdb_id          TEXT NOT NULL DEFAULT '',
  tvdb_id          TEXT NOT NULL DEFAULT '',
  poster_path      TEXT NOT NULL DEFAULT '',
  backdrop_path    TEXT NOT NULL DEFAULT '',
  thumb_path       TEXT NOT NULL DEFAULT '',
  logo_path        TEXT NOT NULL DEFAULT '',
  image_tag        TEXT NOT NULL DEFAULT '',
  container        TEXT NOT NULL DEFAULT '',
  bitrate          INTEGER NOT NULL DEFAULT 0,
  streams_json     TEXT NOT NULL DEFAULT '[]',
  chapters_json    TEXT NOT NULL DEFAULT '[]',
  date_created     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX native_items_type ON native_items(type, sort_name);
CREATE INDEX native_items_series ON native_items(series_id, season_num, episode_num);
CREATE INDEX native_items_season ON native_items(season_id, episode_num);
CREATE INDEX native_items_path ON native_items(path);
CREATE INDEX native_items_tmdb ON native_items(tmdb_id);
CREATE INDEX native_items_source ON native_items(source_id);

CREATE TABLE native_people (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  photo_path TEXT NOT NULL DEFAULT '',
  tmdb_id    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX native_people_name ON native_people(name COLLATE NOCASE);

CREATE TABLE native_item_people (
  item_id   TEXT NOT NULL REFERENCES native_items(id) ON DELETE CASCADE,
  person_id TEXT NOT NULL REFERENCES native_people(id) ON DELETE CASCADE,
  role      TEXT NOT NULL DEFAULT '',
  kind      TEXT NOT NULL DEFAULT 'Actor',
  ord       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (item_id, person_id, kind)
);
CREATE INDEX native_item_people_person ON native_item_people(person_id);

CREATE TABLE native_user_data (
  user_id          INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  item_id          TEXT NOT NULL REFERENCES native_items(id) ON DELETE CASCADE,
  played           INTEGER NOT NULL DEFAULT 0,
  play_count       INTEGER NOT NULL DEFAULT 0,
  position_ticks   INTEGER NOT NULL DEFAULT 0,
  is_favorite      INTEGER NOT NULL DEFAULT 0,
  last_played_date TEXT NOT NULL DEFAULT '',
  updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (user_id, item_id)
);
CREATE INDEX native_user_data_played ON native_user_data(user_id, last_played_date DESC);
