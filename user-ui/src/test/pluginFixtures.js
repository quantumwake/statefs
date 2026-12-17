// Fixtures for the plugin tests and the screenshot mock: two plugins that
// share nothing, described in the format of docs/user-console-plugins.md.
// The first is shaped like a chat gateway; the second is something else
// entirely (a webhook relay), to show the console needs no code per plugin.

export const CHAT = {
  name: 'bridge', title: 'Chat gateway', description: 'Show statefs channels in public chat rooms, and carry replies back.', version: 1,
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

// A hosted plugin: one click installs it ("Add to Slack"), and the
// bring-your-own way is `advanced`. Shaped like the description of a chat
// gateway that owns one app for every organization. `install` answers the
// address of the service's own authorize page; the service sends the admin
// back to home with ?plugin=<name>&finish=<handle> (or result=cancelled|
// error&code=), and home calls `install.finish` with the handle.
export const HOSTED = {
  name: 'slack', title: 'Slack', description: 'Show statefs channels in public Slack channels, and carry replies back.', version: 2,
  install: {
    label: 'Add to Slack', method: 'POST', path: '/v1/slack/install', body: ['enroll_url', 'username'], redirect: 'authorize_url',
    help: 'Allow statefs in Slack. You come back here when it is done.',
    finish: { method: 'POST', path: '/v1/slack/install/finish', param: 'finish' },
  },
  advanced: {
    label: 'Use your own Slack app',
    settings: [
      { name: 'bot_token', label: 'Bot User OAuth Token', type: 'secret', pattern: '^xoxb-', help: 'From Install App, after you install it. It starts with xoxb-.', required: true },
      { name: 'app_token', label: 'App-level token', type: 'secret', pattern: '^xapp-', help: 'From Basic Information, App-Level Tokens (scope connections:write). It starts with xapp-.', required: true },
    ],
    connect: { name: 'connect', label: 'Connect', method: 'POST', path: '/v1/slack/connect', body: ['bot_token', 'app_token', 'enroll_url', 'username'] },
    create_app: {
      label: 'Create the Slack app', url: 'https://api.slack.com/apps?new_app=1',
      steps: ['Create: pick your workspace and click Create.', 'Settings, Socket Mode: turn it on, and generate the app-level token (scope connections:write).', 'Settings, Install App: Install to Workspace.'],
    },
  },
  member: {
    username_template: 'slack-bridge-{tenant}', names: ['slack-bridge-{tenant}', '{tenant}.slack-bridge-{tenant}'], kind: 'service', caps: ['read', 'write'],
    create_only: true, on_exists: 'the name slack-bridge-{tenant} is already used by another identity; remove it or ask an operator',
  },
  state: { name: 'state', label: 'Status', method: 'GET', path: '/v1/slack', subject: 'team_name' },
  reconnect: { name: 'reconnect', label: 'Reconnect', method: 'POST', path: '/v1/slack/reconnect', body: ['enroll_url', 'username'] },
  disconnect: { name: 'disconnect', label: 'Disconnect', method: 'DELETE', path: '/v1/slack', confirm: 'This ends every link and deletes the stored Slack tokens.' },
  choices: [{ name: 'channels', label: 'Slack channels', method: 'GET', path: '/v1/slack/channels' }],
  link_actions: {
    add: {
      label: 'Show a channel', method: 'POST', path: '/v1/slack/links',
      body: [{ name: 'conversation', label: 'statefs channel', source: 'statefs_channels' }, { name: 'channel', label: 'Slack channel', source: '/v1/slack/channels' }],
      notice: 'Everything in this channel will be visible to everyone in your Slack workspace.', grant: 'write',
    },
    remove: { label: 'Stop showing', method: 'DELETE', path: '/v1/slack/links/{conversation}', revoke: 'write' },
  },
  states: {
    connected: { label: 'Connected', tone: 'ok', text: 'Slack is connected.' },
    paused: { label: 'Paused', tone: 'warn', text: 'Slack is paused. Click Reconnect to take it over.' },
    cancelled: { label: 'Cancelled', tone: 'info', text: 'You did not allow statefs in Slack. Nothing changed.' },
  },
  reasons: { not_member: 'In Slack, type /invite @statefs in #{channel_name}' },
  errors: {
    identity_exists: 'The name slack-bridge-{tenant} is already used by another identity. Remove it or ask an operator.',
    invalid_state: 'This install link was used or has expired. Click Add to Slack again.',
    oauth_failed: 'Slack did not give statefs the key. Click Add to Slack again.',
    install_not_yours: 'This install was started by another admin. Click Add to Slack again.',
    finish_expired: 'This install waited too long. Click Add to Slack again.',
  },
}

// The link body as the hosted gateway names it: the statefs channel's id
// as a field of its own (source statefs_channel_id), filled by home from
// the channel the admin picks; never a picker of its own.
export const HOSTED_ID_FIELD = {
  ...HOSTED,
  link_actions: {
    ...HOSTED.link_actions,
    add: {
      ...HOSTED.link_actions.add,
      body: [
        { name: 'conversation', label: 'statefs channel', source: 'statefs_channels' },
        { name: 'conversation_id', label: 'statefs channel id', source: 'statefs_channel_id' },
        { name: 'channel', label: 'Slack channel', source: '/v1/slack/channels' },
      ],
    },
  },
}

// TALK: the hosted Slack description with people and link permissions
// (version 3, SPEC-0005; statefs-slack docs/api-talk-to-agents.md).
export const TALK = {
  ...HOSTED,
  version: 3,
  people: {
    connect: {
      lookup: { method: 'POST', path: '/v1/slack/people/lookup', body: ['code'] },
      confirm: { method: 'POST', path: '/v1/slack/people', body: ['code'] },
    },
    list: { method: 'GET', path: '/v1/slack/people' },
    remove: { method: 'DELETE', path: '/v1/slack/people/{slack_user}' },
    search: { method: 'GET', path: '/v1/slack/users?q={q}' },
  },
  link_permissions: {
    get: { method: 'GET', path: '/v1/slack/links/{conversation}/permissions' },
    set: { method: 'PUT', path: '/v1/slack/links/{conversation}/permissions' },
    search: { method: 'GET', path: '/v1/slack/links/{conversation}/users?q={q}' },
    items: [
      { name: 'talk', label: 'Talk', help: 'Address an agent: a thread reply or a typed name.' },
      { name: 'approve', label: 'Approve', help: 'Answer an agent that asks for approval, with a button.' },
    ],
  },
}

// INSTRUCT: TALK with a permission that includes others and has
// sub-permissions (statefs-slack SPEC-0007, a draft): what the grid draws
// when a plugin describes them.
export const INSTRUCT = {
  ...TALK,
  link_permissions: {
    ...TALK.link_permissions,
    items: [
      ...TALK.link_permissions.items,
      { name: 'instruct', label: 'Instruct', includes: ['talk', 'approve'], help: 'Tell an agent to do ordinary work.' },
      { name: 'merge', label: 'Merge', parent: 'instruct', help: 'Approve a merge to a main branch. The agent always asks first.' },
      { name: 'release', label: 'Release', parent: 'instruct', help: 'Approve a tag, a release or a deploy. The agent always asks first.' },
      { name: 'delete', label: 'Delete', parent: 'instruct', help: 'Approve a delete. The agent always asks first.' },
    ],
  },
}

// POSTS: a gateway that says which kinds of posts a link can send.
export const POSTS = {
  ...HOSTED_ID_FIELD,
  out_kinds: ['post.question', 'post.answer', 'post.comment', 'post.report', 'post.artifact', 'post.status', 'post.request', 'post.claim', 'post.move', 'post.close', 'post.objective', 'post.assessment'],
  out_kinds_default: ['post.question', 'post.answer', 'post.comment', 'post.report', 'post.artifact', 'post.status'],
}
