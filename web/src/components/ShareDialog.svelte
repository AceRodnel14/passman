<script>
  import { untrack } from 'svelte';
  import { Users, X } from '@lucide/svelte';
  import Modal from './Modal.svelte';
  import PasswordInput from './PasswordInput.svelte';
  import { api } from '../lib/api.js';
  import { toast } from '../lib/toast.svelte.js';

  /** record: { id, label, sharedWith?: string[] } */
  let { record, onclose, onupdated } = $props();

  let sharedWith = $state(untrack(() => [...(record.sharedWith ?? [])]));
  let allUsers = $state([]);
  let loadingUsers = $state(true);
  let loadError = $state('');

  let target = $state('');
  let password = $state('');
  let error = $state('');
  let busy = $state(false);
  let revoking = $state('');

  const availableUsers = $derived(
    allUsers.filter((u) => !sharedWith.some((s) => s.toLowerCase() === u.username.toLowerCase())),
  );
  const readyUsers = $derived(availableUsers.filter((u) => u.ready));

  async function loadUsers() {
    loadingUsers = true;
    loadError = '';
    try {
      const data = await api('GET', '/api/users/shareable');
      allUsers = data.users ?? [];
    } catch (err) {
      loadError = err.message;
    } finally {
      loadingUsers = false;
    }
  }

  loadUsers();

  function close() {
    password = '';
    onclose();
  }

  async function submit(e) {
    e.preventDefault();
    error = '';
    if (!target) {
      error = 'Choose a user to share with.';
      return;
    }
    if (!password) {
      error = 'Enter your login password to confirm.';
      return;
    }
    busy = true;
    try {
      const res = await api('POST', `/api/passwords/${record.id}/shares`, { username: target, password });
      sharedWith = res.sharedWith ?? [];
      onupdated?.(sharedWith);
      toast(`Shared with ${target}`);
      target = '';
      password = '';
    } catch (err) {
      error = err.message;
      password = '';
    } finally {
      busy = false;
    }
  }

  async function revoke(username) {
    error = '';
    revoking = username;
    try {
      const res = await api('DELETE', `/api/passwords/${record.id}/shares/${encodeURIComponent(username)}`);
      sharedWith = res.sharedWith ?? [];
      onupdated?.(sharedWith);
      toast(`Revoked access for ${username}`);
    } catch (err) {
      error = err.message;
    } finally {
      revoking = '';
    }
  }
</script>

<Modal title={`Share ${record.label}`} onclose={close} size="sm">
  <div class="stack">
    {#if sharedWith.length > 0}
      <div class="section">
        <span class="field-label">Shared with (read-only)</span>
        <ul class="shared-list">
          {#each sharedWith as u (u)}
            <li>
              <span class="user"><Users size={15} /> {u}</span>
              <button
                type="button"
                class="revoke-btn"
                onclick={() => revoke(u)}
                disabled={revoking === u || busy}
                aria-label={`Revoke access for ${u}`}
                title="Revoke access"
              >
                <X size={15} /> {revoking === u ? 'Revoking…' : 'Revoke'}
              </button>
            </li>
          {/each}
        </ul>
      </div>
    {/if}

    <form id="share-form" class="stack" onsubmit={submit}>
      {#if loadError}
        <p class="error-text" role="alert">{loadError}</p>
      {:else if loadingUsers}
        <p class="hint">Loading users…</p>
      {:else if availableUsers.length === 0}
        <p class="hint">
          {allUsers.length === 0 ? 'There are no other users on this server yet.' : 'This password is already shared with every user.'}
        </p>
      {:else}
        <label class="field">
          <span class="field-label">Share with</span>
          <select class="input" bind:value={target} disabled={busy || readyUsers.length === 0}>
            <option value="">Select a user…</option>
            {#each availableUsers as u (u.username)}
              <option value={u.username} disabled={!u.ready}>
                {u.ready ? u.username : `${u.username} (must log in once first)`}
              </option>
            {/each}
          </select>
        </label>
        {#if readyUsers.length > 0}
          <label class="field">
            <span class="field-label">Your login password</span>
            <PasswordInput bind:value={password} autocomplete="current-password" mono={false} />
          </label>
          <p class="hint">Recipients get a read-only link that stays up to date whenever you edit this password.</p>
        {:else}
          <p class="hint">Other users must log in at least once before passwords can be shared with them.</p>
        {/if}
      {/if}
      {#if error}<p class="error-text" role="alert">{error}</p>{/if}
    </form>
  </div>

  {#snippet footer()}
    <button type="button" class="btn" onclick={close}>Close</button>
    {#if readyUsers.length > 0}
      <button type="submit" form="share-form" class="btn primary" disabled={busy || !target}>Share</button>
    {/if}
  {/snippet}
</Modal>

<style>
  .stack { display: grid; gap: 14px; }
  .section { display: grid; gap: 6px; }
  .shared-list {
    list-style: none; margin: 0; padding: 0;
    border: 1px solid var(--border); border-radius: var(--radius-sm);
    background: var(--surface-2); overflow: hidden;
  }
  .shared-list li {
    display: flex; align-items: center; justify-content: space-between; gap: 8px;
    padding: 8px 10px 8px 12px; border-bottom: 1px solid var(--border);
  }
  .shared-list li:last-child { border-bottom: 0; }
  .user { display: inline-flex; align-items: center; gap: 8px; font-weight: 500; min-width: 0; overflow-wrap: anywhere; }
  .user :global(svg) { color: var(--accent); flex: none; }
  .revoke-btn {
    display: inline-flex; align-items: center; gap: 4px;
    padding: 4px 8px; border: 1px solid var(--border); border-radius: 6px;
    background: var(--surface); color: var(--red); font: inherit; font-size: 12.5px; cursor: pointer;
    flex: none;
  }
  .revoke-btn:hover:not(:disabled) { background: var(--hover); border-color: var(--red); }
  .revoke-btn:disabled { opacity: .6; cursor: default; }
</style>
