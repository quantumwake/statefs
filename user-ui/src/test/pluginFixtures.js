// Fixtures for the plugin tests and the screenshot mock: two plugins that
// share nothing, described in the format of docs/user-console-plugins.md.
// The first is shaped like a chat gateway; the second is something else
// entirely (a webhook relay), to show the console needs no code per plugin.

export const CHAT = {
  name: 'chat', title: 'Chat gateway', description: 'Show statefs channels in public chat rooms, and carry replies back.', version: 1,
  create_app: {
    label: 'Create the chat app', url: 'https://chat.example.com/apps/new?manifest=abc',
    steps: ['Create: pick your workspace and click Create.', 'Turn on live mode and generate the app token.', 'Install the app to the workspace.'],
  },
  member: {
    username_template: 'bridge-{tenant}', names: ['bridge-{tenant}', '{tenant}.bridge-{tenant}'], kind: 'service', caps: ['read', 'write'],
    create_only: true, on_exists: 'the name bridge-{tenant} is already used by another identity; remove it or ask an operator',
    help: 'Add the member with create_only, then enroll it.',
  },
  settings: [
    { name: 'bot_token', label: 'Bot token', type: 'secret', pattern: '^xoxb-', help: 'It starts with xoxb-.', required: true },
    { name: 'app_token', label: 'App-level token', type: 'secret', pattern: '^xapp-', help: 'It starts with xapp-.', required: true },
  ],
  state: { name: 'state', label: 'Status', method: 'GET', path: '/v1/chat', subject: 'team_name' },
  connect: { name: 'connect', label: 'Connect', method: 'POST', path: '/v1/chat/connect', body: ['bot_token', 'app_token', 'enroll_url', 'username'] },
  reconnect: { name: 'reconnect', label: 'Reconnect', method: 'POST', path: '/v1/chat/reconnect', body: ['enroll_url', 'username'] },
  disconnect: { name: 'disconnect', label: 'Disconnect', method: 'DELETE', path: '/v1/chat', confirm: 'This ends every link and deletes the stored tokens.' },
  choices: [{ name: 'rooms', label: 'Rooms', method: 'GET', path: '/v1/chat/rooms' }],
  link_actions: {
    add: {
      label: 'Show a channel', method: 'POST', path: '/v1/chat/links',
      body: [{ name: 'conversation', label: 'statefs channel', source: 'statefs_channels' }, { name: 'channel', label: 'Chat room', source: '/v1/chat/rooms' }],
      notice: 'Everything in this channel will be visible to everyone in your workspace.', grant: 'write',
    },
    remove: { label: 'Stop showing', method: 'DELETE', path: '/v1/chat/links/{conversation}', revoke: 'write' },
  },
  states: { paused: { label: 'Paused', tone: 'warn', text: 'The service stopped reading. Reconnect to resume.' } },
  reasons: { not_member: 'In the chat app, type /invite @statefs in {channel_name}' },
  errors: { socket_mode_off: 'Live mode is off: turn it on in the app settings.' },
}

// A plugin of another kind: no member, one text setting and one secret,
// no links, a state of its own.
export const RELAY = {
  name: 'relay', title: 'Webhook relay', description: 'Send new posts to a webhook.', version: 1,
  create_app: { label: '', url: '', steps: ['Copy the signing secret from the relay dashboard.'] },
  settings: [
    { name: 'endpoint', label: 'Endpoint', type: 'text', pattern: '^https://', help: 'An https URL.', required: true },
    { name: 'secret', label: 'Signing secret', type: 'secret', help: '', required: true },
  ],
  state: { name: 'state', label: 'Status', method: 'GET', path: '/v1/relay' },
  connect: { name: 'connect', label: 'Start relaying', method: 'PUT', path: '/v1/relay', body: ['endpoint', 'secret'] },
  disconnect: { name: 'disconnect', label: 'Stop', method: 'DELETE', path: '/v1/relay', confirm: 'Stop relaying posts?' },
}
