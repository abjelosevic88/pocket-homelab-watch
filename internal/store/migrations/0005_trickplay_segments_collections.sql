-- Media segments (auto-detected intros, recaps, credits/outros), Collections (BoxSets),
-- and strictly per-person Playlists for the built-in Pocket Watch library.

CREATE TABLE native_segments (
  item_id     TEXT NOT NULL REFERENCES native_items(id) ON DELETE CASCADE,
  type        TEXT NOT NULL,                 -- Intro | Outro | Recap | Preview | Commercial
  start_ticks INTEGER NOT NULL,
  end_ticks   INTEGER NOT NULL,
  source      TEXT NOT NULL DEFAULT 'auto',  -- chapter | audio | black | manual
  updated_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (item_id, type)
);

CREATE TABLE native_collections (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL,
  sort_name     TEXT NOT NULL DEFAULT '',
  overview      TEXT NOT NULL DEFAULT '',
  poster_path   TEXT NOT NULL DEFAULT '',
  backdrop_path TEXT NOT NULL DEFAULT '',
  auto_key      TEXT NOT NULL DEFAULT '',    -- non-empty when auto-created from NFO <set>
  created_by    INTEGER NOT NULL DEFAULT 0,
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX native_collections_name ON native_collections(sort_name COLLATE NOCASE);

CREATE TABLE native_collection_items (
  collection_id TEXT NOT NULL REFERENCES native_collections(id) ON DELETE CASCADE,
  item_id       TEXT NOT NULL REFERENCES native_items(id) ON DELETE CASCADE,
  ord           INTEGER NOT NULL DEFAULT 0,
  added_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (collection_id, item_id)
);
CREATE INDEX native_collection_items_item ON native_collection_items(item_id);

CREATE TABLE native_playlists (
  id         TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  overview   TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX native_playlists_user ON native_playlists(user_id, updated_at DESC);

CREATE TABLE native_playlist_items (
  playlist_id TEXT NOT NULL REFERENCES native_playlists(id) ON DELETE CASCADE,
  item_id     TEXT NOT NULL REFERENCES native_items(id) ON DELETE CASCADE,
  ord         INTEGER NOT NULL DEFAULT 0,
  added_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  PRIMARY KEY (playlist_id, item_id)
);
CREATE INDEX native_playlist_items_item ON native_playlist_items(item_id);
