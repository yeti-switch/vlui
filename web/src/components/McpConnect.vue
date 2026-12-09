<script setup lang="ts">
// How to point an AI agent at /mcp: the command for Claude Code, and the same
// as an .mcp.json entry for clients configured by file. The agent signs in as
// the user, so it is offered those tools of their rail that the deployment
// opens to agents (mcp_allowed).
import { computed, onMounted, ref } from 'vue'
import { useCopy } from '../copy'
import type { MCPInfo } from '../types'

const props = defineProps<{ mcp: MCPInfo }>()
const emit = defineEmits<{ close: [] }>()

const dialog = ref<HTMLDialogElement | null>(null)
const userEl = ref<HTMLElement | null>(null)
const localEl = ref<HTMLElement | null>(null)
const jsonEl = ref<HTMLElement | null>(null)
const { copy, label } = useCopy()

onMounted(() => dialog.value?.showModal?.())

// A word for a POSIX shell: as it is when nothing in it is special, else in
// single quotes. The URL and client id come from the config, and a "?" or "&"
// pasted bare would be the shell's to interpret.
function sh(word: string) {
  return /^[A-Za-z0-9_@%+=:,./-]+$/.test(word) ? word : `'${word.replaceAll("'", `'\\''`)}'`
}

// The same command at two scopes: user registers the server for every project,
// local only for the directory Claude Code is started in.
function command(scope: 'user' | 'local') {
  const m = props.mcp
  const port = m.callback_port ? ` --callback-port ${m.callback_port}` : ''
  return `claude mcp add --scope ${scope} --transport http ${sh(m.server_name)} ${sh(m.url)} --client-id ${sh(m.client_id)}${port}`
}
const userCommand = computed(() => command('user'))
const localCommand = computed(() => command('local'))

const config = computed(() => {
  const m = props.mcp
  const oauth: Record<string, unknown> = { clientId: m.client_id }
  if (m.callback_port) oauth.callbackPort = m.callback_port
  if (m.auth_server_metadata_url) oauth.authServerMetadataUrl = m.auth_server_metadata_url
  return JSON.stringify({ mcpServers: { [m.server_name]: { type: 'http', url: m.url, oauth } } }, null, 2)
})

/* Closing on the backdrop. The content fills the dialog box edge to edge (the
   padding is on .content), so the only clicks that land on the dialog element
   itself are on the backdrop — and only if the press started there too: a
   drag that selects a command and is released outside the box sends its click
   to the common ancestor, which is the dialog, and must not close it. */
let pressedOnBackdrop = false
function onMousedown(e: MouseEvent) {
  pressedOnBackdrop = e.target === dialog.value
}
function onClick(e: MouseEvent) {
  if (pressedOnBackdrop && e.target === dialog.value) dialog.value?.close()
  pressedOnBackdrop = false
}
</script>

<template>
  <!-- keydown.stop: the page's own shortcuts (r, l, f, Escape) listen on the
       window and must not act behind an open dialog. Escape still closes it:
       that is the dialog's default action, which stopping propagation keeps. -->
  <dialog
    ref="dialog"
    class="mcp"
    aria-labelledby="mcp-title"
    @close="emit('close')"
    @mousedown="onMousedown"
    @click="onClick"
    @keydown.stop
  >
    <div class="content">
    <header>
      <h2 id="mcp-title">Connect an AI agent</h2>
      <button type="button" class="ghost" aria-label="Close" @click="dialog?.close()">✕</button>
    </header>

    <p>
      Agents search these logs over MCP at <code>{{ mcp.url }}</code>. They sign in with your account and are
      offered the tools of the rail on the left that this deployment opens to agents, each restricted to the same
      logs as in the UI. They cannot change anything.
    </p>

    <h3>Claude Code</h3>
    <p>In every project:</p>
    <div class="snippet">
      <pre ref="userEl" class="cmd">{{ userCommand }}</pre>
      <button type="button" class="ghost" @click="copy('user', userCommand, userEl)">{{ label('user', 'Copy') }}</button>
    </div>
    <p>Only in the directory you run it in:</p>
    <div class="snippet">
      <pre ref="localEl" class="cmd">{{ localCommand }}</pre>
      <button type="button" class="ghost" @click="copy('local', localCommand, localEl)">{{ label('local', 'Copy') }}</button>
    </div>
    <p class="muted">
      Then restart Claude Code, run <code>/mcp</code>, pick <code>{{ mcp.server_name }}</code> and choose
      Authenticate. A browser window opens to sign in.
    </p>

    <h3>Other clients (<code>.mcp.json</code>)</h3>
    <div class="snippet">
      <pre ref="jsonEl">{{ config }}</pre>
      <button type="button" class="ghost" @click="copy('json', config, jsonEl)">{{ label('json', 'Copy') }}</button>
    </div>
    <p class="muted">
      <template v-if="mcp.callback_port">
        The client must listen for the sign-in on port {{ mcp.callback_port }}: it is the only redirect the
        provider accepts.
      </template>
      <template v-if="mcp.auth_server_metadata_url">
        If sign-in cannot find the authorization server, add the <code>authServerMetadataUrl</code> line above to
        the server's entry; the command has no option for it.
      </template>
    </p>
    </div>
  </dialog>
</template>

<style scoped>
.mcp {
  width: min(640px, calc(100vw - 32px));
  padding: 0;
  color: var(--text);
  background: var(--bg-raised);
  border: 1px solid var(--border);
  border-radius: 8px;
  box-shadow: 0 8px 24px rgb(0 0 0 / 25%);
}
.mcp::backdrop { background: rgb(0 0 0 / 40%); }
.content { padding: 16px 20px 20px; }
/* No gaps for a click to fall through to the dialog element: margins of the
   first and last child would otherwise collapse out of .content. */
.content > :first-child { margin-top: 0; }
.content > :last-child { margin-bottom: 0; }

header { display: flex; align-items: center; justify-content: space-between; }
h2 { margin: 0; font-size: 16px; }
h3 { margin: 16px 0 6px; font-size: 13px; }
p { margin: 8px 0; font-size: 13px; line-height: 1.5; }

.snippet { display: flex; align-items: flex-start; gap: 8px; }
pre {
  flex: 1;
  min-width: 0;
  margin: 0;
  padding: 8px 10px;
  overflow-x: auto;
  font-family: var(--mono);
  font-size: 12px;
  background: var(--bg-sunken);
  border-radius: 4px;
}
pre.cmd { white-space: pre-wrap; word-break: break-all; }
</style>
