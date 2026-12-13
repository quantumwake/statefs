# Plugins in the user console (home)

The user console, home, has a **Plugins** section for organization admins. A plugin is a separate service that connects another tool to an organization, for example a gateway that shows statefs channels in a chat workspace. home draws each plugin's screen from a **description** that the plugin serves. home has no code of any one plugin. A new plugin needs no change to home.

home never loads code from a plugin: no iframe, no remote script. It renders the description as text, fields and buttons, and makes the calls the description names.

## What an admin sees

![The plugin list](images/user-console-plugins/1-list-light.png)

![Add to Slack, with the own-app form collapsed](images/user-console-plugins/2-not-connected-light.png)

1. **Plugins** lists one card for each configured plugin: its name, what it does and its state.
2. **Open** shows the plugin's screen. Not connected: the set-up steps and link, the settings, and **Connect**. A plugin that offers an [install action](#install) shows one button instead (for example **Add to Slack**), and keeps the settings form collapsed under an [advanced](#advanced) label.
3. Connected: the state, the links the plugin keeps between statefs channels and its own, **Disconnect**, and, when the plugin is paused, **Reconnect**.

Only admins see the section, and only when at least one plugin is configured.

## Configure the plugins

The console's runtime configuration (`/config.json`) has a `plugins` key: a list of plugin service URLs.

```json
{ "plugins": ["https://plugin.example.com"] }
```

| Key | Meaning |
|---|---|
| `plugins` | A list of `http://` or `https://` URLs. Other values, and repeats, are dropped. An empty list, or no key, hides the section. |

In the container, `CONSOLE_PLUGINS` holds the URLs, separated by commas (`"https://a.example.com,https://b.example.com"`). In the Helm chart, set `userConsole.plugins`, a list. The chart also adds each plugin's origin to the console's `connect-src`, because the browser calls the plugin directly. With another deployment, add the origins to `CSP_CONNECT_SRC` yourself.

A plugin must also let the console call it from the browser: answer CORS for the console's origin, and allow the `Authorization` and `Content-Type` headers.

## What home calls

`GET <url>/v1/plugin` needs no token and answers the description. Every other call carries the admin's acting token as `Authorization: Bearer <token>`. The plugin checks the token itself. home calls only the paths the description names, and refuses a path that is not on the plugin's own host (it must start with one `/`).

## The description

One JSON object. Every key except `name` is optional. home ignores keys it does not know.

```json
{
  "name": "chat",
  "title": "Chat gateway",
  "description": "Show statefs channels in public chat rooms.",
  "version": 1,
  "create_app": {
    "label": "Create the chat app",
    "url": "https://chat.example.com/apps/new",
    "steps": ["Create the app.", "Turn on live mode.", "Install it."]
  },
  "member": {
    "username_template": "bridge-{tenant}",
    "names": ["bridge-{tenant}", "{tenant}.bridge-{tenant}"],
    "kind": "service",
    "caps": ["read", "write"],
    "create_only": true,
    "on_exists": "the name bridge-{tenant} is already used by another identity"
  },
  "settings": [
    { "name": "bot_token", "label": "Bot token", "type": "secret", "pattern": "^xoxb-", "help": "It starts with xoxb-.", "required": true }
  ],
  "state":      { "method": "GET",    "path": "/v1/chat", "subject": "team_name" },
  "connect":    { "label": "Connect",    "method": "POST",   "path": "/v1/chat/connect",   "body": ["bot_token", "enroll_url", "username"] },
  "reconnect":  { "label": "Reconnect",  "method": "POST",   "path": "/v1/chat/reconnect", "body": ["enroll_url", "username"] },
  "disconnect": { "label": "Disconnect", "method": "DELETE", "path": "/v1/chat", "confirm": "This ends every link." },
  "choices": [{ "name": "rooms", "method": "GET", "path": "/v1/chat/rooms" }],
  "link_actions": {
    "add": {
      "label": "Show a channel", "method": "POST", "path": "/v1/chat/links",
      "body": [
        { "name": "conversation", "label": "statefs channel", "source": "statefs_channels" },
        { "name": "channel", "label": "Chat room", "source": "/v1/chat/rooms" }
      ],
      "notice": "Everything in this channel will be visible to everyone in your workspace.",
      "grant": "write"
    },
    "remove": { "label": "Stop showing", "method": "DELETE", "path": "/v1/chat/links/{conversation}", "revoke": "write" }
  },
  "states":  { "paused": { "label": "Paused", "tone": "warn", "text": "Reconnect to resume." } },
  "reasons": { "not_member": "In the chat app, type /invite @statefs in {channel_name}" },
  "errors":  { "socket_mode_off": "Live mode is off: turn it on in the app settings." }
}
```

| Key | Meaning |
|---|---|
| `name`, `title`, `description`, `version` | Shown on the card and the page. `title` defaults to `name`. |
| `install` | A redirect action: one button that installs the plugin by sending the admin to the service's own page. See [Install](#install). |
| `redirect_origins` | Extra origins (https only) that `install` may send the admin to. See [Install](#install). |
| `advanced` | `{label, settings, connect, create_app}`: the bring-your-own way, collapsed under `label` when there is an `install`. See [Advanced](#advanced). |
| `create_app` | The set-up help. `url` (http or https only) shows as a button labelled `label`. `steps` is an ordered list. |
| `settings[]` | The fields the admin fills in. `type` is `secret` (a password field) or `text`. `pattern` is a regular expression checked before anything is sent. `help` shows under the field. |
| `member` | The statefs identity the plugin acts as. See [Connect](#connect). `{tenant}` is the organization's slug. |
| `state` | The call that answers the plugin's state. `subject` names the field to show beside the state word (default: the first of `team_name`, `account`, `workspace`, `name`). |
| `connect`, `reconnect`, `disconnect` | A call: `method`, `path`, `label`, and `body`, the names of the values to send. `confirm` is a question home asks before the call. A plugin without `reconnect` shows no Reconnect button. |
| `choices[]` | Lists the plugin serves for the pickers in `link_actions`. A list answers an array of `{id, name, member}`. |
| `link_actions` | `add` and `remove`: how a link is made and ended. See [Links](#links). |
| `states`, `reasons`, `errors` | Words for states, link refusals and error codes. See [Words](#words). |

### The state call

`state` answers a JSON object:

| Field | Meaning |
|---|---|
| `connected` | `true` or `false`. |
| `state` | A state word. Without it, home uses `connected` or `disconnected`. |
| `reason` | Why the plugin is in that state. |
| the `subject` field | A name to show, for example the workspace. |
| `links` | The plugin's links. Each is an object with the names of the `add` body (`conversation`, `channel`), an optional `<name>_name` for display (`channel_name`), `state` and `reason`. |

### Connect

When the admin clicks **Connect** (or **Reconnect**), home does these steps in order and stops at the first that fails:

1. Look for the plugin's member in the organization: a member of `kind` with one of `names`. If there is none, add `username_template` with `create_only` when the description says so. A name that another identity holds is refused (`identity_exists`): home stops and shows `on_exists`. It never seats an identity that exists elsewhere.
2. Take the username the directory answered. It may differ from the template: in an organization made from an account, the directory prefixes it with the organization's slug. Mint an enrollment URL for that username with the capabilities in `caps`.
3. Call the action. The `body` lists the names to send. home knows the values of the `settings`, `enroll_url` and `username`, and sends those the body names.

Secret fields are cleared as soon as their values are sent. They are never logged and never shown again. A plugin without a `member` skips steps 1 and 2.

### Install

`install` is `{label, method, path, body, redirect}`: a call, like `connect`, whose answer holds an address. It is the main button of a plugin that does not need the admin to paste anything.

```json
"install": { "label": "Add to Slack", "method": "POST", "path": "/v1/slack/install", "body": ["enroll_url", "username"], "redirect": "authorize_url" },
"redirect_origins": ["https://auth.example.com"]
```

When the admin clicks the button, home does these steps in order and stops at the first that fails:

1. The member and the enrollment, exactly as for [Connect](#connect): find the member by `names`, else add it with `create_only` and stop on `identity_exists` (showing `on_exists`); then mint the enrollment URL for the username the directory answered.
2. Call `path` with the fields `body` names (`enroll_url`, `username`) and the acting token as Bearer.
3. Read the field that `redirect` names from the answer, check it, and navigate the top window to it.

home navigates only to an address that passes all of these: the scheme is `https`, the URL has no user name or password, and its origin is `https://slack.com` or is listed in `redirect_origins`. `redirect_origins` is a list of https origins (for example `https://auth.example.com`); entries that are not https origins are dropped. An address that fails the check is not opened: home shows "the plugin answered an address that this console will not open". A plugin that sends the admin elsewhere must list that origin.

The install button is shown only when `install` has a path on the plugin's host and a `redirect` field name.

### Advanced

`advanced` holds the way where the admin brings their own app and settings:

```json
"advanced": {
  "label": "Use your own Slack app",
  "settings": [ ... ],
  "connect": { "label": "Connect", "method": "POST", "path": "/v1/slack/connect", "body": ["bot_token", "app_token", "enroll_url", "username"] },
  "create_app": { "label": "Create the Slack app", "url": "https://api.slack.com/apps?new_app=1", "steps": ["..."] }
}
```

- With an `install`, home shows the form collapsed under `label`. The admin opens it to see the set-up steps, the settings and **Connect**.
- Without an `install`, the form is the main view, as before, and `label` is not shown.
- `settings`, `connect` and `create_app` are the same keys as at the top. A description without `advanced` keeps them at the top and works as before. When both are present, `advanced` wins.

### The return

The plugin sends the admin back to home when the install ends, with a query:

```
/?plugin=<name>&result=connected|cancelled|error[&code=<code>]
```

home reads it when it loads, takes the query out of the address (`history.replaceState`), signs the admin in first if the session ended, and opens that plugin's page (`name` is the description's `name`). It shows:

| `result` | Words |
|---|---|
| `connected` | `states.connected.text` |
| `cancelled` | `states.cancelled.text` |
| `error` | `errors[<code>]` (the plugin's words for the code) |

A `result` or `plugin` that does not match this form is ignored. The result is shown once: opening the page again does not show it.

### Links

A link ties a statefs channel to something in the plugin. `add.body` lists the fields of the new link. Each field has a `source`: `statefs_channels` lists the organization's channels; a path (one of the `choices`) lists the plugin's own. `notice` shows beside the form. When `grant` is set, home first gives the plugin's member that access on the statefs channel, then calls the plugin. `remove` calls the plugin first, then takes the grant back. In `remove.path`, `{conversation}` and any other name in the link's fields are replaced and URL-encoded.

For the statefs side, home sends the channel's name as the value.

The Slack-side list (`choices`) shows every channel the plugin answers. A plugin that joins public channels itself may omit `member`; a channel with `member: false` shows as "not joined yet" and is still selectable.

A link in the state `refused` shows the text for its `reason` and a **Check again** button, which reads the state again.

### Words

- `states` maps a state word to `{label, tone, text}`. `connected` and `cancelled` are also the words of the [return](#the-return). `tone` is one of `ok`, `warn`, `bad`, `info`, `faint`. home knows `connected`, `running`, `paused`, `pending`, `refused` and `disconnected`. An unknown word shows as itself, with dashes and underscores read as spaces.
- `reasons` maps a reason to a sentence. `{name}` is replaced from the link's fields. Without an entry, the reason shows as words.
- `errors` maps an error code to a sentence. An error from a plugin is `{"error": "<plain words>", "code": "<code>"}`. home shows, in this order: the `errors` entry for the code; a sentence for a common code (`unauthorized`, `forbidden`, `too_large`, `directory_unavailable`, `internal`); the plugin's own `error` text.

## Try it without a cluster

`user-ui/mock/server.mjs` (a fake directory) and `user-ui/mock/plugin.mjs` (a fake plugin) run the page on your machine:

```bash
cd user-ui
MOCK_PLUGINS=http://localhost:9151 node mock/server.mjs &        # the fake directory, port 9100
node mock/plugin.mjs &                                           # the fake plugin, port 9151
CLUSTER_PROXY=http://localhost:9100 npm run dev
```

`MOCK_PLUGIN_KIND=hosted node mock/plugin.mjs` serves a description with an install action and a fake authorize page (`/fake-slack/authorize?result=connected|cancelled|error&code=`) that redirects back to home (`MOCK_HOME_URL`, default `http://localhost:5184`). Its install answers `https://slack.com/...`, which a browser cannot reach offline: `mock/screenshots.mjs` routes that address to the fake page.

Sign in as `alice` with the password `demo`. `node mock/screenshots.mjs` makes the screenshots of this page, light and dark.
