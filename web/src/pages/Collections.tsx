// Collections (BoxSets — household, including auto-grouped movie series) and personal Playlists.
import React, { useEffect, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { api, V1 } from '../lib/api'
import type { Title } from '../lib/types'
import { Img, PosterCard } from '../components/cards'
import { useCrumb } from '../components/Layout'
import { Icon } from '../components/icons'
import { Confirm, Field, Loading, Modal, errMsg, useToast } from '../components/ui'

export interface MediaGroup {
  id: string
  name: string
  overview?: string
  auto?: boolean
  item_count: number
  poster?: string
  backdrop?: string
  first_item_id?: string
  items?: Title[]
  updated_at: string
}

export function MediaGroupsPage({ kind }: { kind: 'collections' | 'playlists' }) {
  const { toast } = useToast()
  const [list, setList] = useState<MediaGroup[] | null>(null)
  const [creating, setCreating] = useState(false)
  const [name, setName] = useState('')
  const [overview, setOverview] = useState('')
  const [busy, setBusy] = useState(false)
  const isCol = kind === 'collections'
  const label = isCol ? 'Collections' : 'Playlists'
  const one = isCol ? 'collection' : 'playlist'
  useCrumb(label)

  const load = () => api.get<MediaGroup[]>(`${V1}/${kind}`).then(setList).catch(e => toast(errMsg(e), 'err'))
  useEffect(() => { setList(null); load() }, [kind]) // eslint-disable-line react-hooks/exhaustive-deps

  const create = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!name.trim() || busy) return
    setBusy(true)
    try {
      await api.post(`${V1}/${kind}`, { name: name.trim(), overview: overview.trim() })
      setName(''); setOverview(''); setCreating(false)
      toast(`${isCol ? 'Collection' : 'Playlist'} created`)
      load()
    } catch (e2) { toast(errMsg(e2), 'err') } finally { setBusy(false) }
  }

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <h1>{label}</h1>
          <p className="muted small">
            {isCol ? 'Movie trilogies and household box sets (auto-grouped from NFO tags or created by hand).' : 'Your own ordered lists of films and episodes — private to your account.'}
          </p>
        </div>
        <button type="button" className="btn primary" onClick={() => setCreating(true)}><Icon name="plus" size={15} />New {one}</button>
      </div>
      {!list ? <Loading /> : list.length === 0 ? (
        <div className="empty">
          <Icon name={isCol ? 'layers' : 'list'} size={28} />
          <h3>No {label.toLowerCase()} yet</h3>
          <p className="muted small">Create one here, or add any film or episode from its page via the ··· menu.</p>
          <button type="button" className="btn primary" onClick={() => setCreating(true)}><Icon name="plus" size={15} />New {one}</button>
        </div>
      ) : (
        <div className="poster-grid">
          {list.map(g => (
            <Link key={g.id} to={`/${kind}/${g.id}`} className="tile">
              <span className="tile-art"><Img src={g.poster} w={320} alt={g.name} /></span>
              <span className="tile-title ellipsis">{g.name}</span>
              <span className="tile-sub ellipsis">{g.item_count} {g.item_count === 1 ? 'title' : 'titles'}{g.auto ? ' · Auto' : ''}</span>
            </Link>
          ))}
        </div>
      )}
      {creating && (
        <Modal title={`New ${one}`} onClose={() => setCreating(false)} size="sm">
          <form onSubmit={create} className="stack">
            <Field label="Name"><input value={name} onChange={e => setName(e.target.value)} autoFocus required placeholder={isCol ? 'e.g. Back to the Future' : 'e.g. Friday night'} /></Field>
            <Field label="Description (optional)"><input value={overview} onChange={e => setOverview(e.target.value)} placeholder="Optional note" /></Field>
            <div className="form-actions">
              <button type="button" className="btn" onClick={() => setCreating(false)}>Cancel</button>
              <button className="btn primary" disabled={busy || !name.trim()}>Create</button>
            </div>
          </form>
        </Modal>
      )}
    </div>
  )
}

export function MediaGroupDetailPage({ kind }: { kind: 'collections' | 'playlists' }) {
  const { id = '' } = useParams()
  const navigate = useNavigate()
  const { toast } = useToast()
  const [group, setGroup] = useState<MediaGroup | null>(null)
  const [err, setErr] = useState('')
  const [editing, setEditing] = useState(false)
  const [name, setName] = useState('')
  const [overview, setOverview] = useState('')
  const [del, setDel] = useState(false)
  const isCol = kind === 'collections'
  const one = isCol ? 'collection' : 'playlist'

  const load = () => api.get<MediaGroup>(`${V1}/${kind}/${id}`).then(g => { setGroup(g); setName(g.name); setOverview(g.overview || ''); setErr('') }).catch(e => setErr(errMsg(e)))
  useEffect(() => { setGroup(null); load() }, [id, kind]) // eslint-disable-line react-hooks/exhaustive-deps
  useCrumb(group?.name)

  if (err) return <div className="callout danger"><Icon name="alert" size={15} />{err}</div>
  if (!group) return <Loading />

  const items = group.items || []
  const firstPlayable = items.find(i => i.playable)

  const saveEdit = async (e: React.FormEvent) => {
    e.preventDefault()
    try {
      await api.put(`${V1}/${kind}/${group.id}`, { name: name.trim(), overview: overview.trim() })
      setEditing(false); toast('Saved'); load()
    } catch (e2) { toast(errMsg(e2), 'err') }
  }

  const removeItem = async (itemId: string) => {
    try {
      await api.del(`${V1}/${kind}/${group.id}/items/${itemId}`)
      toast('Removed')
      load()
    } catch (e2) { toast(errMsg(e2), 'err') }
  }

  const removeGroup = async () => {
    try {
      await api.del(`${V1}/${kind}/${group.id}`)
      toast(`${isCol ? 'Collection' : 'Playlist'} deleted`)
      navigate(`/${kind}`, { replace: true })
    } catch (e2) { toast(errMsg(e2), 'err') }
  }

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <Link to={`/${kind}`} className="eyebrow link"><Icon name="chevron-left" size={12} />{isCol ? 'Collections' : 'Playlists'}</Link>
          <h1>{group.name}</h1>
          {group.overview && <p className="muted small">{group.overview}</p>}
        </div>
        <div className="row wrap">
          {firstPlayable && <button type="button" className="btn primary" onClick={() => navigate(`/play/${firstPlayable.id}`)}><Icon name="play" size={15} />Play</button>}
          <button type="button" className="btn sm" onClick={() => setEditing(true)}>Edit</button>
          <button type="button" className="btn sm ghost danger-text" onClick={() => setDel(true)}>Delete</button>
        </div>
      </div>

      {items.length === 0 ? (
        <div className="empty">
          <h3>Empty {one}</h3>
          <p className="muted small">Open any film, show or episode and choose “Add to {one}…” from its ··· menu.</p>
        </div>
      ) : (
        <div className="poster-grid">
          {items.map(t => (
            <div key={t.id} className="stack" style={{ gap: 6 }}>
              <PosterCard t={t} />
              <button type="button" className="btn ghost sm" onClick={() => removeItem(t.id)}><Icon name="x" size={13} />Remove</button>
            </div>
          ))}
        </div>
      )}

      {editing && (
        <Modal title={`Edit ${one}`} onClose={() => setEditing(false)} size="sm">
          <form onSubmit={saveEdit} className="stack">
            <Field label="Name"><input value={name} onChange={e => setName(e.target.value)} autoFocus required /></Field>
            <Field label="Description"><input value={overview} onChange={e => setOverview(e.target.value)} /></Field>
            <div className="form-actions">
              <button type="button" className="btn" onClick={() => setEditing(false)}>Cancel</button>
              <button className="btn primary" disabled={!name.trim()}>Save</button>
            </div>
          </form>
        </Modal>
      )}
      {del && <Confirm confirmLabel="Delete" title={`Delete “${group.name}”?`} message="Your films and shows stay untouched on disk." onCancel={() => setDel(false)} onConfirm={removeGroup} />}
    </div>
  )
}

export function AddToGroupModal({ kind, itemId, itemName, onClose }: { kind: 'collections' | 'playlists'; itemId: string; itemName: string; onClose: () => void }) {
  const { toast } = useToast()
  const [list, setList] = useState<MediaGroup[] | null>(null)
  const [newName, setNewName] = useState('')
  const [busy, setBusy] = useState(false)
  const isCol = kind === 'collections'
  const one = isCol ? 'collection' : 'playlist'

  useEffect(() => {
    api.get<MediaGroup[]>(`${V1}/${kind}`).then(setList).catch(() => setList([]))
  }, [kind])

  const addExisting = async (g: MediaGroup) => {
    setBusy(true)
    try {
      await api.post(`${V1}/${kind}/${g.id}/items`, { item_id: itemId })
      toast(`Added to “${g.name}”`)
      onClose()
    } catch (e) { toast(errMsg(e), 'err') } finally { setBusy(false) }
  }

  const createAndAdd = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!newName.trim() || busy) return
    setBusy(true)
    try {
      await api.post(`${V1}/${kind}`, { name: newName.trim(), item_ids: [itemId] })
      toast(`Created “${newName.trim()}” and added ${itemName}`)
      onClose()
    } catch (e2) { toast(errMsg(e2), 'err') } finally { setBusy(false) }
  }

  return (
    <Modal title={`Add to ${one}`} onClose={onClose} size="sm">
      <div className="stack">
        <p className="muted small" style={{ margin: 0 }}>Choose a {one} for <b>{itemName}</b> or create a new one.</p>
        {!list ? <Loading /> : list.length > 0 && (
          <div className="stack" style={{ gap: 6 }}>
            {list.map(g => (
              <button key={g.id} type="button" className="btn" style={{ justifyContent: 'space-between' }} disabled={busy} onClick={() => addExisting(g)}>
                <span>{g.name}</span>
                <span className="muted small">{g.item_count}</span>
              </button>
            ))}
          </div>
        )}
        <form onSubmit={createAndAdd} className="row">
          <input value={newName} onChange={e => setNewName(e.target.value)} placeholder={`New ${one} name…`} disabled={busy} />
          <button className="btn primary sm" disabled={busy || !newName.trim()}>Create &amp; add</button>
        </form>
      </div>
    </Modal>
  )
}
