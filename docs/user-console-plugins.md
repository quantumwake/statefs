# Plugins in the user console (home)

The user console, home, has a **Plugins** section for organization admins. A plugin is a separate service that connects another tool to an organization, for example a gateway that shows statefs channels in a chat workspace. home draws each plugin's screen from a **description** that the plugin serves. A new plugin needs no change to home. home has words of its own only for the people, the permissions and the types of posts of a link.

home never loads code from a plugin: no iframe, no remote script. It renders the description as text, fields and buttons, and makes the calls the description names.

## Trust

A plugin listed in the console's configuration is trusted as a tenant admin of each organization whose admin opens it. When an admin opens a plugin's page or acts on it, home sends the plugin that admin's acting token. The plugin can use the token as the admin can, until it expires.

home limits where the token goes:

- The Plugins list reads only each plugin's public description. It sends no token.
- The token goes to a plugin only on that plugin's page: to read its state when the page opens, every 30 seconds while the page is visible (never while it is hidden), and for an action the admin starts.
- Plugin URLs are https (see [Configure the plugins](#configure-the-plugins)).

The description does not choose what home writes to the directory. The rules for the plugin's member, its capabilities and its grants are fixed in home (see [Connect](#connect) and [Links](#links)).

A narrower token, valid only for the plugin's own calls, is planned.

**The connect page is the one exception to "admins only".** A plugin that offers [people](#people-and-permissions) sends a person a private link to home. When that person, who may be any member, clicks **Connect**, home sends the plugin that person's acting token, once. Nothing else of a non-admin goes to a plugin.

## What an admin sees

![The plugin list](images/user-console-plugins/1-list-light.png)

![Add to Slack, with the own-app form collapsed](images/user-console-plugins/2-not-connected-light.png)

1. **Plugins** lists one card for each configured plugin: its name, what it does, and its host. The list does not read the plugins' state.
2. **Open** shows the plugin's page with its host and its state. Not connected: the set-up steps and link, the settings, and **Connect**. A plugin that offers an [install action](#install) shows one button instead (for example **Add to Slack**), and keeps the settings form collapsed under an [advanced](#advanced) label.
3. Connected: the state, the links the plugin keeps between statefs channels and its own, **Disconnect**, and, when the plugin is paused, **Reconnect**.

home shows Connect, the install button, the links and Disconnect only when it knows the state. When the state call fails, the page shows the error and **Retry**:

![The state cannot be read: the error and Retry](images/user-console-plugins/11-state-error-light.png)

When home cannot read a plugin's description (the plugin service is not deployed, is down, or this console may not call it), the card and the page show the plugin as **Unavailable**, with the reason and **Retry**, and no other action:

![A listed plugin service that is not running: Unavailable and Retry](images/user-console-plugins/12-unavailable-light.png)

Only admins see the section, and only when at least one plugin is configured. The one page for any person is a plugin's [connect page](#people-and-permissions).

## Configure the plugins

The console's runtime configuration (`/config.json`) has a `plugins` key: a list of entries.

```json
{ "plugins": [{ "url": "https://slack-gw.example.com", "redirectOrigins": ["https://slack.com"] }] }
```

| Key | Meaning |
|---|---|
| `url` | The plugin service. `https://` only; `http://` only on `localhost` or `127.0.0.1`, for development. No user name or password, no query, no fragment. A path is allowed. |
| `redirectOrigins` | The https origins that this plugin's install may send the admin to. Without the key: `["https://slack.com"]`. An empty list, or a list with no valid https origin, allows none. See [Install](#install). |

An entry may also be a plain URL string: it gets the default `redirectOrigins`. An entry with a URL that fails the rules is dropped, a `redirectOrigins` entry that is not an https origin is dropped, and a repeated URL is dropped. An empty list, or no key, hides the section.

In the container, `CONSOLE_PLUGINS` holds the entries, separated by commas. Each entry is a URL, optionally followed by its redirect origins, each after a `|`. A URL alone gets the default; a URL followed by a single `|` (`https://a.example.com|`) allows no redirect:

```
CONSOLE_PLUGINS="https://slack-gw.example.com|https://slack.com,https://relay.example.com"
```

In the Helm chart, set `userConsole.plugins`, a list of `{url, redirectOrigins}` or of URL strings:

```yaml
userConsole:
  plugins:
    - url: https://slack-gw.example.com
      redirectOrigins: [https://slack.com]
    - https://relay.example.com
```

The chart refuses a URL that is not https (except `http://localhost` and `http://127.0.0.1`), a host with characters other than letters, digits, dots and dashes (or `[...]` for an IPv6 address), and a user name, query or fragment. It refuses a redirect origin that is not `https://host[:port]`. It also adds each plugin's origin to the console's `connect-src`, because the browser calls the plugin directly. With another deployment, add the origins to `CSP_CONNECT_SRC` yourself.

A plugin must also let the console call it from the browser: answer CORS for the console's origin, and allow the `Authorization` and `Content-Type` headers.

## What home calls

`GET <url>/v1/plugin` needs no token and answers the description. Every other call carries the admin's acting token as `Authorization: Bearer <token>`, and is made only from the plugin's page (see [Trust](#trust)). The plugin checks the token itself.

home calls only the paths the description names. A path must start with one `/`. home refuses a path with a `.` or `..` segment, a backslash, or an encoded dot, slash or backslash (`%2e`, `%2f`, `%5c`), before and after it fills in values.

When a plugin answers `401`, home presents the admin's credential again only when the acting token expires within 60 seconds. Otherwise it shows the plugin's error.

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
    "username_template": "chat-bridge-{tenant}",
    "kind": "service",
    "caps": ["read", "write"],
    "on_exists": "the name chat-bridge-{tenant} is already used by another identity"
  },
  "settings": [
    { "name": "bot_token", "label": "Bot token", "type": "secret", "pattern": "^xoxb-", "help": "It starts with xoxb-.", "required": true }
  ],
  "state":      { "method": "GET",    "path": "/v1/chat", "subject": "team_name" },
  "connect":    { "label": "Connect",    "method": "POST",   "path": "/v1/chat/connect",   "body": ["bot_token", "enroll_url", "username"] },
  "reconnect":  { "label": "Reconnect",  "method": "POST",   "path": "/v1/chat/reconnect", "body": ["enroll_url", "username"] },
  "disconnect": { "label": "Disconnect", "method": "DELETE", "path": "/v1/chat", "confirm": "This ends every link.", "revoke": true },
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
| `install` | A redirect action: one button that installs the plugin by sending the admin to the service's own page, and a finish step. See [Install](#install). |
| `advanced` | `{label, settings, connect, create_app}`: the bring-your-own way, collapsed under `label` when there is an `install`. See [Advanced](#advanced). |
| `create_app` | The set-up help. `url` (http or https only) shows as a button labelled `label`. `steps` is an ordered list. |
| `settings[]` | The fields the admin fills in. `type` is `secret` (a password field, with autocomplete off) or `text`. `pattern` is checked before anything is sent; see [Patterns](#patterns). `help` shows under the field. |
| `member` | The statefs identity the plugin acts as. See [Connect](#connect). `{tenant}` is the organization's slug. |
| `state` | The call that answers the plugin's state. `subject` names the field to show beside the state word (default: the first of `team_name`, `account`, `workspace`, `name`). |
| `connect`, `reconnect`, `disconnect` | A call: `method` (`GET`, `POST`, `PUT`, `PATCH` or `DELETE`), `path`, `label`, and `body`, the names of the values to send. `confirm` is a question home asks before the call. A plugin without `reconnect` shows no Reconnect button. `disconnect.revoke` (default `true`): see [Links](#links). |
| `choices[]` | Lists the plugin serves for the pickers in `link_actions`. A list answers an array of `{id, name, member}`. |
| `link_actions` | `add` and `remove`: how a link is made and ended. See [Links](#links). |
| `states`, `reasons`, `errors` | Words for states, link refusals and error codes. See [Words](#words). |

A description from an earlier version may hold `member.names`, `member.create_only` and `redirect_origins`. home ignores them: the rules below decide.

### The state call

`state` answers a JSON object:

| Field | Meaning |
|---|---|
| `connected` | `true` or `false`. |
| `state` | A state word. Without it, home uses `connected` or `disconnected`. |
| `reason` | Why the plugin is in that state. |
| the `subject` field | A name to show, for example the workspace. |
| `links` | The plugin's links. Each is an object with the names of the `add` body (`conversation`, `channel`), optionally `conversation_id` (the statefs channel's id), an optional `<name>_name` for display (`channel_name`), `state` and `reason`. |

### Connect

When the admin clicks **Connect** (or **Reconnect**), home does these steps in order and stops at the first that fails:

1. Check the member the description asks for, before any call. home refuses the action when:
   - `kind` is not `service` or `agent` (the default is `service`);
   - `username_template` is not `<name>-{tenant}` or `<name>-<word>-{tenant}` (more words allowed, each `[a-z0-9]+`), where `<name>` is the description's `name` in lowercase with every other character than `a-z`, `0-9` and `-` made a `-`, at most 30 characters. For the plugin `slack`, `slack-bridge-{tenant}` gives the member `slack-bridge-acme` in the organization `acme`. A template that names another member (for example `{tenant}.ci-agent`) is refused;
   - `caps` holds anything but `read` and `write` (the default is both).
2. Look for the plugin's member in the organization. home derives two names: `username_template` with `{tenant}` filled in, and the directory's `<slug>.` form of that name (for example `chat-bridge-acme` and `acme.chat-bridge-acme`). A member with one of those names is reused only when it has the description's `kind`, is not an admin, and the admin confirms it in a dialog ("Use the existing member acme.chat-bridge-acme for Chat gateway?"). Discard stops the action before any enrollment. Any other member with one of those names stops the action: home never gives an admin, a person or another kind of member to a plugin. A member the action has just added is not confirmed again.
3. If there is no member, add the derived name, always with `create_only`. A name that another identity holds is refused (`identity_exists`): home stops and shows `on_exists`. It never seats an identity that exists elsewhere.
4. Take the username the directory answered (it must be one of the two names). Mint an enrollment URL for it with `caps`.
5. Call the action. The `body` lists the names to send. home knows the values of the `settings`, `enroll_url` and `username`, and sends those the body names.

When the action fails, home revokes the enrollment it minted (by its token, which the directory answers beside the URL).

Secret fields are cleared as soon as their values are sent. They are never logged and never shown again. A plugin without a `member` skips steps 1 to 4.

### Patterns

A setting's `pattern` is a prefix check, a suffix check, or both, written as a regular expression: `^xoxb-` (starts with), `\.json$` (ends with), `^abc$` (is exactly). The text between the anchors is literal; escape a special character with `\`. home does not check a pattern of any other form, or one longer than 200 characters. A value longer than 512 characters is refused. An empty optional field is skipped and the other fields are still checked.

### Install

`install` is `{label, method, path, body, redirect, help, finish}`: a call, like `connect`, whose answer holds an address, and the call that finishes the install when the admin comes back. It is the main button of a plugin that does not need the admin to paste anything.

```json
"install": {
  "label": "Add to Slack", "method": "POST", "path": "/v1/slack/install",
  "body": ["enroll_url", "username"], "redirect": "authorize_url",
  "help": "Allow statefs in Slack. You come back here when it is done.",
  "finish": { "method": "POST", "path": "/v1/slack/install/finish", "param": "finish" }
}
```

When the admin clicks the button, home does these steps in order and stops at the first that fails:

1. The member and the enrollment, exactly as for [Connect](#connect).
2. Call `path` with the fields `body` names (`enroll_url`, `username`) and the acting token as Bearer.
3. Read the field that `redirect` names from the answer, check it, and navigate the top window to it.

home navigates only to an address that passes all of these: the scheme is `https`, the URL has no user name or password, and its origin is in the plugin's `redirectOrigins` in the console's configuration (default `https://slack.com`). The description cannot add an origin. An address that fails the check is not opened: home shows "the plugin answered an address that this console will not open", and revokes the enrollment URL.

`help` is the sentence under the install's heading. The install button is shown only when `install` has a path on the plugin's host and a `redirect` field name. A description with an `install` and a top-level `connect` (no `advanced`) shows both.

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
- Without an `install`, the form is the main view, and `label` is not shown.
- `settings`, `connect` and `create_app` are the same keys as at the top. A description without `advanced` keeps them at the top. When both are present, `advanced` wins.

### The return

The plugin sends the admin back to home when the install ends, with one of these queries:

```
/?plugin=<name>&finish=<handle>
/?plugin=<name>&result=cancelled|error[&code=<code>]
```

When home loads with one of them, it takes the query out of the address (`history.replaceState`) and holds it in this browser tab for 5 minutes. If no admin is signed in, home keeps it and goes on after the sign-in. Then home opens that plugin's page. `name` is the description's `name`; when two configured plugins have the same name, home opens the one the install started from. A return for a name that no configured plugin has is dropped.

When the admin clicks the install button, home keeps the install in this tab for 15 minutes: the plugin URL, the organization, and the enrollment token. Signing out, or entering another organization, drops it and any held return.

- `finish`: home calls `install.finish` only for an install started in this tab, for the same plugin URL and the same organization, within 15 minutes. Any other handle is dropped, and home shows "This install was not started here." home calls `install.finish` with the acting token and the body `{"<param>": "<handle>"}`, and shows "Finishing the install…" while it runs. Then it reads the state. It says the install is finished, with the subject (for example the workspace), only when the state it read after the call says connected. When the finish call fails, home shows the plugin's words for the error code (`errors[<code>]`, for example `install_not_yours` or `finish_expired`) and revokes the enrollment URL of the install.
- `result=cancelled`: home shows `states.cancelled.text` and revokes the enrollment URL.
- `result=error`: home shows `errors[<code>]` and revokes the enrollment URL.

The plugin must bind the finish handle to the organization and the admin of the install call, and refuse a finish from another organization or another admin. home's check above is not enough on its own: the handle comes from an address anyone can make.

home never shows "connected" from the address alone. A `result=connected` (from an older plugin) is confirmed by reading the state, like a finish. A `plugin`, `finish` or `result` that does not match this form is ignored. A return is used once: opening the page again does not repeat it.

![Back from Slack: the finish call runs](images/user-console-plugins/5-finishing-light.png)

![The state confirms the install](images/user-console-plugins/6-finished-light.png)

### Links

A link ties a statefs channel to something in the plugin. `add.body` lists the fields of the new link. Each field has a `source`: `statefs_channels` lists the organization's channels and sends the picked channel's name; `statefs_channel_id` sends the id of that same channel (home fills it, the admin does not pick it); a path (one of the `choices`) lists the plugin's own. `notice` shows beside the form.

![Show a channel: the statefs channel found by name, picked by id](images/user-console-plugins/8-show-a-channel-light.png)

The statefs channels are searched on the server by name (**Find a channel**), 50 at a time (**More channels**), so an organization with any number of channels can pick one. The admin picks a channel by its id. home sends the plugin the channel's name in the field (`conversation`), and its id in `<field>_id` (`conversation_id`) and in any field with the source `statefs_channel_id`. A channel that is not found stops the step with a plain error.

`grant` and `revoke` are `read` or `write`; any other value is ignored. home grants only to the plugin's member found by the rules of [Connect](#connect).

- **Add**: when `grant` is set, home reads the member's grant on the channel. With no grant, home grants the access, then calls the plugin; if the plugin refuses the link, home revokes it again. A grant that already gives the access is used as it is. A narrower grant (read, when the link needs write) stops the step: home never raises a grant it did not make, because it could not tell later that it raised it.
- **Remove**: home calls the plugin first. Then, when `remove.revoke` is set, home revokes the member's grant on the channel only when no other link of this plugin uses that channel, and only when the grant is the access home gives (`revoke`). In `remove.path`, `{conversation}` and any other name in the link's fields are replaced and URL-encoded.
- **Disconnect**: after the plugin's disconnect call, home revokes the member's grants that it made for the plugin's links (the access `add.grant` names). A failure on one channel does not stop the others; home lists every channel it could not revoke. `disconnect.revoke: false` keeps them.

home finds a link's channel by its `<field>_id` (or its `statefs_channel_id` field) when the state answer has it, else by its exact name.

The plugin-side list (`choices`) shows every item the plugin answers. A channel with `member: false` shows as "not joined yet" and is still selectable.

A link in the state `refused` shows the text for its `reason` and a **Check again** button, which reads the state again.

### People and permissions

Description `version: 3`. A plugin may let each person connect their own user in its tool (for example a Slack user) to their member, and let an admin say, on each link, who may do what there. home stays generic: it makes only the calls the description names.

```json
"people": {
  "connect": {
    "lookup":  {"method": "POST", "path": "/v1/slack/people/lookup", "body": ["code"]},
    "confirm": {"method": "POST", "path": "/v1/slack/people", "body": ["code"]}
  },
  "list":   {"method": "GET",    "path": "/v1/slack/people"},
  "remove": {"method": "DELETE", "path": "/v1/slack/people/{slack_user}"},
  "search": {"method": "GET",    "path": "/v1/slack/users?q={q}"}
},
"link_permissions": {
  "get": {"method": "GET", "path": "/v1/slack/links/{conversation}/permissions"},
  "set": {"method": "PUT", "path": "/v1/slack/links/{conversation}/permissions"},
  "items": [{"name": "talk", "label": "Talk", "help": "Address an agent: a thread reply or a typed name."}]
}
```

**Connect (any person).** The plugin gives the person a private link: `<home>/plugins/<name>/connect#code=<code>&org=<organization>`.

1. home takes the link out of the address at once and holds it in the tab for 10 minutes, across the sign-in. Sign-out drops it.
2. `org` only chooses the organization. When it is not the one the person is in, home enters it once, before any call to the plugin. After a page load home holds no credential, so the person signs in again and the link is kept. home never shows `org`.
3. home calls `lookup` with `{"code"}` in the body (never in a path, so no server log has it). The answer names the user, the workspace, the organization and the member. The plugin refuses a token of another organization (`wrong_tenant`), and home refuses an answer that names another organization.
4. home shows only what the plugin answered, and calls `confirm` only when the person clicks **Connect**. The person's own token says who they are: home sends no member name. The plugin checks the token with the directory.
5. home drops the code when it is used, refused as expired (`code_expired`), or cancelled. After a temporary error (`rate_limited`, the network) the person can try again.

![The connect card](images/user-console-plugins/13-connect-light.png)

![Connected](images/user-console-plugins/14-connected-light.png)

**Permissions of a link (admin).** A link of the state answer with a `conversation` shows **Permissions**: one grid with a row for each person and a column for each item, and a toggle in each cell. The admin finds a person one time, with **Add a person** (`search`, at most 20 people), then sets each permission.

- The first row is **All connected people**. Its toggle gives the permission to everyone who connected (`mode: all`). The toggles of single people are then on and locked. Off brings their own settings back.
- A toggle makes or removes a pair: the user and the member the selection is for. No pair at all is `nobody`, the default. A row with no permission is not saved.
- The plugin also answers who the user is `connected` to now. home shows that member, **Waiting: not connected** (selected before they connected), or **Not active: select again** (connected to another member now).
- **Save** sends each pair back as it came. Only **Select again**, or a toggle that the admin turns on, names the member of now. So a person who connected to another member is never selected again by a save for another reason. A pair that changed in the meantime is refused (`selection_changed`), and home reads the settings again.
- home shows the user id beside the name, because two people can have one name. home does not show the tool's pictures: the console loads no image from another host.

![The permissions of a link: people and toggles](images/user-console-plugins/15-talk-light.png)

Two optional keys of an item say how permissions relate. home only draws them; the plugin enforces them.

| Key | Meaning | In the grid |
|---|---|---|
| `includes: ["talk"]` | This permission gives the named ones too. | The toggles of the named ones are on and locked. They are not saved as their own setting. |
| `parent: "instruct"` | A sub-permission: it needs its parent. One level only. | It sits under the heading of its parent, and is locked until the parent is on. When the parent goes off, it goes off. |

An unknown name in either key is ignored. A plugin must treat a sub-permission with no parent as off.

![A permission that includes others, with three sub-permissions (preview data)](images/user-console-plugins/17-sub-permissions-light.png)

**People (admin).** `list` shows who connected, to which member, and since when. **Remove** asks first, then calls `remove`.

![The people of the plugin](images/user-console-plugins/16-people-light.png)

An older description (no `people`, no `link_permissions`) shows none of this.

### The types of posts of a link

When the description has `out_kinds` and a link in the state answer has the field `kinds`, home shows **Types of posts** on it. An admin selects what goes from the statefs channel to the plugin: questions, comments, requests, and so on. It is one direction only. What people may send into statefs is in the permissions of the link.

| Field | Where | Meaning |
|---|---|---|
| `kinds` | each link of the state answer, and the body of `link_actions.add` | the kinds that go out. An empty list is the default of the plugin. `all` is each kind |
| `out_kinds` | the description | the kinds that a link can select. Without it, home does not show the list |
| `out_kinds_default` | the description | the kinds of an empty list |

A save sends the add call again, with the same fields and the new list. The plugin must replace the link and keep its permissions. home sends the list in a fixed order, and it sends an empty list when the selection is the default. It never saves a selection of nothing. Before a save, home reads the state again: when another admin changed the list or removed the link, it saves nothing.

The names that a person reads are in home (`src/lib/pluginPosts.js`). A kind that home does not know shows with its technical name.

### Words

- `states` maps a state word to `{label, tone, text}`. `cancelled` is also the word of the [return](#the-return). `tone` is one of `ok`, `warn`, `bad`, `info`, `faint`. home knows `connected`, `running`, `paused`, `pending`, `refused` and `disconnected`. An unknown word shows as itself, with dashes and underscores read as spaces.
- `reasons` maps a reason to a sentence. `{name}` is replaced from the link's fields. Without an entry, the reason shows as words.
- `errors` maps an error code to a sentence. An error from a plugin is `{"error": "<plain words>", "code": "<code>"}`. home shows, in this order: the `errors` entry for the code; a sentence for a common code (`unauthorized`, `forbidden`, `too_large`, `directory_unavailable`, `internal`); the plugin's own `error` text. For people and permissions, home also knows `code_expired`, `wrong_tenant`, `not_a_person`, `member_taken`, `rate_limited`, `selection_changed`, `not_connected` and `link_not_found`.

## Later: a per-tenant gate

Not built. Today every organization may use each configured plugin. The planned design:

- The operator turns a plugin on for one organization with a **tag on the tenant** in the statefs directory (for example `plugin:slack`), from the operator console. Without the tag, the plugin is off. Tenants have no tags today; the directory needs them first.
- The **plugin service enforces it**, not home: an admin can call the service directly with their own token. The service reads the tenant's tags where it already checks the caller (for example the Slack gateway's call to `GET /api/v1/tenant/members`), and refuses an untagged tenant with the error code `plugin_not_enabled`.
- home already has words for `plugin_not_enabled` ("This plugin is not enabled for this organization"). Later it can show a **Not enabled** tag in place of the connect panels.

## Try it without a cluster

`user-ui/mock/server.mjs` (a fake directory) and `user-ui/mock/plugin.mjs` (a fake plugin) run the page on your machine:

```bash
cd user-ui
MOCK_PLUGINS=http://localhost:9151 node mock/server.mjs &        # the fake directory, port 9100
node mock/plugin.mjs &                                           # the fake plugin, port 9151
CLUSTER_PROXY=http://localhost:9100 npm run dev
```

`MOCK_PLUGIN_KIND=talk` serves the hosted description with [people and permissions](#people-and-permissions); `node mock/shot-talk.mjs` makes those screenshots. `MOCK_PLUGIN_KIND=instruct` adds a permission with sub-permissions. `MOCK_PLUGIN_KIND=hosted node mock/plugin.mjs` serves a description with an install action and a fake authorize page (`/fake-slack/authorize?result=connected|cancelled|error&code=`). Allowed (`connected`) redirects back to home (`MOCK_HOME_URL`, default `http://localhost:5184`) with `?finish=<handle>`, and its `POST /v1/slack/install/finish` connects. Its install answers `https://slack.com/...`, which a browser cannot reach offline: `mock/screenshots.mjs` routes that address to the fake page. `POST /__state` with `{"fail": true}` makes its state call answer an error; `{"finishDelayMs": 3000}` holds the finish call.

Sign in as `alice` with the password `demo`. `node mock/screenshots.mjs` makes the screenshots of this page, light and dark.
