import { useState, type FormEvent } from 'react'

import { newId, today, update, useStore, type Member, type Project, type Role } from './store'
import { Dialog, Field } from './ui'

type Notify = (text: string) => void

export function MembersPage({ notify }: { notify: Notify }) {
  const { members } = useStore()
  const [inviting, setInviting] = useState(false)
  const [removing, setRemoving] = useState<Member | null>(null)

  function invite(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const form = new FormData(e.currentTarget)
    const email = String(form.get('email')).trim()
    const role = String(form.get('role')) as Role
    update((s) => ({ ...s, members: [...s.members, { id: newId(), name: email.split('@')[0], email, role, status: 'Invited' }] }))
    setInviting(false)
    notify(`Invitation sent to ${email}.`)
  }

  return (
    <>
      <header className="page-header">
        <div>
          <h1>Members</h1>
          <p>People who can open this workspace.</p>
        </div>
        <button className="primary" onClick={() => setInviting(true)}>
          Invite member
        </button>
      </header>
      <table>
        <thead>
          <tr>
            <th>Name</th>
            <th>Email</th>
            <th>Role</th>
            <th>Status</th>
            <th>
              <span className="sr-only">Actions</span>
            </th>
          </tr>
        </thead>
        <tbody>
          {members.map((m) => (
            <tr key={m.id}>
              <td>
                {m.name}
                {m.you && <span className="badge">You</span>}
              </td>
              <td>{m.email}</td>
              <td>{m.role}</td>
              <td>{m.status}</td>
              <td className="actions">
                {!m.you && (
                  <button className="link danger" onClick={() => setRemoving(m)} aria-label={`Remove ${m.name}`}>
                    Remove
                  </button>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>

      {inviting && (
        <Dialog title="Invite a member" onClose={() => setInviting(false)}>
          <form onSubmit={invite}>
            <Field label="Email address">
              <input name="email" type="email" required placeholder="name@company.com" />
            </Field>
            <Field label="Role" hint="Admins can manage members and settings. Viewers can only read.">
              <select name="role" defaultValue="Member">
                <option>Member</option>
                <option>Admin</option>
                <option>Viewer</option>
              </select>
            </Field>
            <div className="buttons">
              <button type="button" onClick={() => setInviting(false)}>
                Cancel
              </button>
              <button type="submit" className="primary">
                Send invite
              </button>
            </div>
          </form>
        </Dialog>
      )}

      {removing && (
        <Dialog title={`Remove ${removing.name}?`} onClose={() => setRemoving(null)}>
          <p>They lose access to every project in this workspace. You can invite them again later.</p>
          <div className="buttons">
            <button onClick={() => setRemoving(null)}>Cancel</button>
            <button
              className="danger"
              onClick={() => {
                update((s) => ({ ...s, members: s.members.filter((m) => m.id !== removing.id) }))
                notify(`${removing.name} was removed.`)
                setRemoving(null)
              }}
            >
              Remove member
            </button>
          </div>
        </Dialog>
      )}
    </>
  )
}

export function ProjectsPage({ notify }: { notify: Notify }) {
  const { projects } = useStore()
  const [creating, setCreating] = useState(false)

  function create(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const form = new FormData(e.currentTarget)
    const project: Project = {
      id: newId(),
      name: String(form.get('name')).trim(),
      description: String(form.get('description')).trim(),
      visibility: String(form.get('visibility')) as Project['visibility'],
      created: today(),
    }
    update((s) => ({ ...s, projects: [project, ...s.projects] }))
    setCreating(false)
    notify(`Project ${project.name} created.`)
  }

  return (
    <>
      <header className="page-header">
        <div>
          <h1>Projects</h1>
          <p>Each project has its own tasks and members.</p>
        </div>
        <button className="primary" onClick={() => setCreating(true)}>
          New project
        </button>
      </header>
      {projects.length === 0 ? (
        <p className="empty">No projects yet.</p>
      ) : (
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Description</th>
              <th>Visibility</th>
              <th>Created</th>
            </tr>
          </thead>
          <tbody>
            {projects.map((p) => (
              <tr key={p.id}>
                <td>{p.name}</td>
                <td>{p.description || '—'}</td>
                <td>{p.visibility}</td>
                <td>{p.created}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      {creating && (
        <Dialog title="New project" onClose={() => setCreating(false)}>
          <form onSubmit={create}>
            <Field label="Project name">
              <input name="name" required />
            </Field>
            <Field label="Description">
              <textarea name="description" rows={3} />
            </Field>
            <Field label="Visibility" hint="Private projects are visible only to the members you add.">
              <select name="visibility" defaultValue="Workspace">
                <option>Workspace</option>
                <option>Private</option>
              </select>
            </Field>
            <div className="buttons">
              <button type="button" onClick={() => setCreating(false)}>
                Cancel
              </button>
              <button type="submit" className="primary">
                Create project
              </button>
            </div>
          </form>
        </Dialog>
      )}
    </>
  )
}

const TIME_ZONES = ['UTC', 'America/Los_Angeles', 'America/New_York', 'Europe/London', 'Europe/Berlin', 'Asia/Tokyo']

export function SettingsPage({ notify }: { notify: Notify }) {
  const { workspaceName, timeZone, apiKeys } = useStore()
  const [creatingKey, setCreatingKey] = useState(false)
  const [newSecret, setNewSecret] = useState<string | null>(null)

  function save(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const form = new FormData(e.currentTarget)
    update((s) => ({ ...s, workspaceName: String(form.get('workspaceName')).trim() || s.workspaceName, timeZone: String(form.get('timeZone')) }))
    notify('Settings saved.')
  }

  function createKey(e: FormEvent<HTMLFormElement>) {
    e.preventDefault()
    const name = String(new FormData(e.currentTarget).get('keyName')).trim()
    const secret = `acme_sk_${[...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, '0')).join('')}`
    update((s) => ({ ...s, apiKeys: [...s.apiKeys, { id: newId(), name, lastFour: secret.slice(-4), created: today() }] }))
    setNewSecret(secret)
  }

  return (
    <>
      <header className="page-header">
        <div>
          <h1>Settings</h1>
          <p>Workspace details and access keys.</p>
        </div>
      </header>

      <section className="card">
        <h2>Workspace</h2>
        <form onSubmit={save} key={`${workspaceName}|${timeZone}`}>
          <Field label="Workspace name">
            <input name="workspaceName" defaultValue={workspaceName} />
          </Field>
          <Field label="Time zone" hint="Due dates and reports use this time zone.">
            <select name="timeZone" defaultValue={timeZone}>
              {TIME_ZONES.map((tz) => (
                <option key={tz}>{tz}</option>
              ))}
            </select>
          </Field>
          <div className="buttons start">
            <button type="submit" className="primary">
              Save changes
            </button>
          </div>
        </form>
      </section>

      <section className="card">
        <header className="section-header">
          <h2>API keys</h2>
          <button onClick={() => setCreatingKey(true)}>Create API key</button>
        </header>
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Key</th>
              <th>Created</th>
            </tr>
          </thead>
          <tbody>
            {apiKeys.map((k) => (
              <tr key={k.id}>
                <td>{k.name}</td>
                <td>
                  <code>acme_sk_…{k.lastFour}</code>
                </td>
                <td>{k.created}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>

      <section className="card danger-zone">
        <h2>Delete workspace</h2>
        <p>Only the workspace owner can delete it. You are an Admin.</p>
        <button className="danger" disabled>
          Delete workspace
        </button>
      </section>

      {creatingKey && (
        <Dialog
          title={newSecret ? 'Copy your new key' : 'Create API key'}
          onClose={() => {
            setCreatingKey(false)
            setNewSecret(null)
          }}
        >
          {newSecret ? (
            <>
              <p>This is the only time the key is shown.</p>
              {/* The guide sees that this box is here but never sends what is in it. */}
              <div className="secret" data-guide-private>
                <code>{newSecret}</code>
              </div>
              <div className="buttons">
                <button
                  onClick={() => {
                    void navigator.clipboard?.writeText(newSecret)
                    notify('Key copied.')
                  }}
                >
                  Copy
                </button>
                <button
                  className="primary"
                  onClick={() => {
                    setCreatingKey(false)
                    setNewSecret(null)
                  }}
                >
                  Done
                </button>
              </div>
            </>
          ) : (
            <form onSubmit={createKey}>
              <Field label="Key name" hint="Something that says where the key is used, e.g. CI pipeline.">
                <input name="keyName" required />
              </Field>
              <div className="buttons">
                <button type="button" onClick={() => setCreatingKey(false)}>
                  Cancel
                </button>
                <button type="submit" className="primary">
                  Create key
                </button>
              </div>
            </form>
          )}
        </Dialog>
      )}
    </>
  )
}
