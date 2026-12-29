// One-click migration / import from Jellyfin into Pocket Watch's built-in Pocket library:
// copies watched marks, resume points and favourites, relinks watch history and watchlist,
// and switches the person over in one step. Jellyfin itself is never modified.
import React, { useEffect, useState } from 'react'
import { api, V1 } from '../lib/api'
import { Icon } from './icons'
import { Field, Modal, Spinner, errMsg, useToast } from './ui'

interface Preview {
  ready: boolean
  detail?: string
  connected_jellyfin?: boolean
  movies_dir?: string
  shows_dir?: string
  played_movies?: number
  played_episodes?: number
  resumable?: number
  favorites?: number
  watches?: number
  watchlist?: number
}

interface MigrateReport {
  ok: boolean
  movies: number
  series: number
  episodes: number
  matched: number
  unmatched: number
  played_migrated: number
  resume_migrated: number
  fav_migrated: number
  watches_relinked: number
}

export function MigrateJellyfinModal({ onClose, onDone }: { onClose: () => void; onDone?: () => void }) {
  const { toast } = useToast()
  const [preview, setPreview] = useState<Preview | null>(null)
  const [url, setUrl] = useState('')
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  const [report, setReport] = useState<MigrateReport | null>(null)

  useEffect(() => {
    api.get<Preview>(`${V1}/migrate/jellyfin/preview`).then(setPreview).catch(e => setErr(errMsg(e)))
  }, [])

  const needsCreds = Boolean(preview && !preview.connected_jellyfin)

  const run = async (e: React.FormEvent) => {
    e.preventDefault()
    if (busy) return
    setBusy(true); setErr('')
    try {
      const body = needsCreds ? { url: url.trim(), username: username.trim(), password } : {}
      const r = await api.post<MigrateReport>(`${V1}/migrate/jellyfin`, body)
      setReport(r)
      toast('Moved to Pocket library')
      onDone?.()
    } catch (e2) {
      setErr(errMsg(e2))
    } finally {
      setBusy(false)
    }
  }

  return (
    <Modal title={preview?.connected_jellyfin ? 'Move from Jellyfin to Pocket library' : 'Import from Jellyfin'} onClose={onClose}>
      {err && <div className="callout danger mb-s"><Icon name="alert" size={15} /><span>{err}</span></div>}
      {preview && !preview.ready && <div className="callout warn mb-s"><Icon name="alert" size={15} /><span>{preview.detail}</span></div>}

      {report ? (
        <div className="stack">
          <div className="callout">
            <Icon name="check-circle" size={16} />
            <div>
              <b>Done! You are now on Pocket Watch’s built-in library.</b>
              <p className="muted small" style={{ margin: '4px 0 0' }}>Your Jellyfin server was not modified — you can switch back at any time, or stop Jellyfin once you are happy.</p>
            </div>
          </div>
          <dl className="set-dl">
            <div><dt>Library indexed</dt><dd>{report.movies} films · {report.series} shows · {report.episodes} episodes</dd></div>
            <div><dt>Watched marks moved</dt><dd>{report.played_migrated}</dd></div>
            <div><dt>Resume points moved</dt><dd>{report.resume_migrated}</dd></div>
            <div><dt>Favourites moved</dt><dd>{report.fav_migrated}</dd></div>
            {report.watches_relinked > 0 && <div><dt>History rows relinked</dt><dd>{report.watches_relinked}</dd></div>}
            {report.unmatched > 0 && <div><dt>Not found on disk</dt><dd>{report.unmatched}</dd></div>}
          </dl>
          <div className="row" style={{ justifyContent: 'flex-end' }}>
            <button type="button" className="btn primary" onClick={onClose}>Done</button>
          </div>
        </div>
      ) : (
        <form className="stack" onSubmit={run}>
          <p className="muted small" style={{ margin: 0 }}>
            Pocket Watch copies your <b>watched marks, resume points and favourites</b> from Jellyfin into its built-in library, relinks your history and watchlist, and switches you over in one step. Your Jellyfin server is never changed.
          </p>

          {preview?.connected_jellyfin && (
            <dl className="set-dl">
              <div><dt>Watched films</dt><dd>{preview.played_movies ?? 0}</dd></div>
              <div><dt>Watched episodes</dt><dd>{preview.played_episodes ?? 0}</dd></div>
              <div><dt>In progress (resume points)</dt><dd>{preview.resumable ?? 0}</dd></div>
              <div><dt>Favourites</dt><dd>{preview.favorites ?? 0}</dd></div>
              {(preview.watches ?? 0) > 0 && <div><dt>History rows to relink</dt><dd>{preview.watches}</dd></div>}
            </dl>
          )}

          {needsCreds && (
            <div className="stack">
              <Field label="Jellyfin address" help="e.g. http://jellyfin:8096 or https://jellyfin.example.com">
                <input value={url} onChange={e => setUrl(e.target.value)} placeholder="https://jellyfin.example.com" required disabled={busy} />
              </Field>
              <div className="two-col">
                <Field label="Username">
                  <input value={username} onChange={e => setUsername(e.target.value)} autoComplete="username" required disabled={busy} />
                </Field>
                <Field label="Password">
                  <input type="password" value={password} onChange={e => setPassword(e.target.value)} autoComplete="current-password" required disabled={busy} />
                </Field>
              </div>
            </div>
          )}

          {busy && (
            <div className="row small">
              <Spinner />
              <span>Scanning media folders, importing your Jellyfin watch state, and switching over…</span>
            </div>
          )}

          <div className="row" style={{ justifyContent: 'flex-end' }}>
            <button type="button" className="btn" onClick={onClose} disabled={busy}>Cancel</button>
            <button type="submit" className="btn primary" disabled={busy || !preview || !preview.ready || (needsCreds && (!url.trim() || !username.trim() || !password))}>
              {busy ? <Spinner /> : <Icon name="server" size={15} />}
              {busy ? 'Migrating…' : (preview?.connected_jellyfin ? 'Move to Pocket library' : 'Import from Jellyfin')}
            </button>
          </div>
        </form>
      )}
    </Modal>
  )
}
