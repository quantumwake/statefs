{{/*
The "start here" page (templates/start-page.yaml). Every URL and command
on it comes from this release's values, so a demo on another port or
under another name gets a page that matches it.

startPage.base: the scheme, domain and port suffix every host shares,
as a dict {scheme, domain, sfx, port}. The domain and the port are
directory.ingress.domain and .port, the values the directory hands out
in its own URLs.
*/}}
{{- define "statefs.startPage.base" -}}
{{- $ing := (.Values.directory | default dict).ingress | default dict -}}
{{- $domain := $ing.domain | default "statefs.localhost" -}}
{{- if not (regexMatch "^[a-z0-9.-]+$" $domain) -}}
{{- fail (printf "startPage: directory.ingress.domain %q must be lowercase letters, digits, dots and dashes" $domain) -}}
{{- end -}}
{{- $port := toString ($ing.port | default "") -}}
{{- if not (regexMatch "^[0-9]*$" $port) -}}
{{- fail (printf "startPage: directory.ingress.port %q must be a port number" $port) -}}
{{- end -}}
{{- $tls := (($ing.tls | default dict).enabled) | default false -}}
{{- $scheme := ternary "https" "http" $tls -}}
{{- $sfx := ternary (printf ":%s" $port) "" (ne $port "") -}}
{{- $hostPort := ternary $port (ternary "443" "80" $tls) (ne $port "") -}}
{{- toJson (dict "scheme" $scheme "domain" $domain "sfx" $sfx "port" $hostPort) -}}
{{- end -}}

{{/* startPage.host: the page's own Ingress host. */}}
{{- define "statefs.startPage.host" -}}
{{- $b := include "statefs.startPage.base" . | fromJson -}}
{{- $h := .Values.startPage.host | default "start" -}}
{{- if not (regexMatch "^[a-z0-9-]+$" $h) -}}
{{- fail (printf "startPage.host %q must be one DNS label (lowercase letters, digits and dashes)" $h) -}}
{{- end -}}
{{- printf "%s.%s" $h $b.domain -}}
{{- end -}}

{{/* startPage.html: the page itself. */}}
{{- define "statefs.startPage.html" -}}
{{- $b := include "statefs.startPage.base" . | fromJson -}}
{{- $url := printf "%s://%%s.%s%s" $b.scheme $b.domain $b.sfx -}}
{{- $name := .Values.startPage.demoName | default "statefs-demo" -}}
{{- if not (regexMatch "^[a-z0-9-]+$" $name) -}}
{{- fail (printf "startPage.demoName %q must be lowercase letters, digits and dashes" $name) -}}
{{- end -}}
{{- $ns := ternary "" (printf " -n %s" .Release.Namespace) (eq .Release.Namespace "default") -}}
{{- $kc := printf "kubectl --kubeconfig .statefs/%s/kubeconfig --context kind-%s%s" $name $name $ns -}}
{{- $mk := ternary "" (printf " NAME=%s" $name) (eq $name "statefs-demo") -}}
{{- $dir := .Values.directory | default dict -}}
{{- $dirName := $dir.fullnameOverride | default .Release.Name -}}
{{- $home := printf $url "home" -}}
{{- $console := printf $url "console" -}}
{{- $directory := printf $url "directory" -}}
{{- $start := printf "%s://%s%s" $b.scheme (include "statefs.startPage.host" .) $b.sfx -}}
{{- $ingress := printf "127.0.0.1:%s" $b.port -}}
{{- $idp := .Values.devIdp | default dict -}}
{{- $idpURL := trimSuffix "/" ($idp.issuer | default "") -}}
{{- $seedUser := ($idp.seedUser | default dict).username | default "check" -}}
{{- $idpAdmin := ($idp.admin | default dict).enabled | default false -}}
{{- $demo := .Values.demoTenant | default dict -}}
{{- $opsSecret := "" -}}
{{- $basic := (($dir.ingress | default dict).consoleBasicAuth) | default dict -}}
{{- if (($dir.ingress | default dict).consoleBasicAuthSecret) -}}
{{- $opsSecret = $dir.ingress.consoleBasicAuthSecret -}}
{{- else if $basic.create -}}
{{- $opsSecret = printf "%s-console-basic-auth" $dirName -}}
{{- end -}}
{{- $secretCmd := printf "%s get secret %%s -o jsonpath='{.data.password}' | base64 --decode; echo" $kc -}}
<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>statefs demo: start here</title>
<style>
:root {
  --base: #0e0e10; --surface: #161618; --elevated: #1e1e22; --line: #28282e; --line-strong: #333338;
  --text: #ece6df; --muted: #9898a0; --dim: #707078; --accent: #8b5cf6; --accent-bright: #a78bfa;
  --warn: #fbbf24; --ok: #34d399;
  color-scheme: dark;
}
* { box-sizing: border-box; }
body { margin: 0; background: var(--base); color: var(--text); font: 15px/1.5 "IBM Plex Sans", system-ui, -apple-system, "Segoe UI", sans-serif; }
code, pre { font-family: "IBM Plex Mono", ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; }
a { color: var(--accent-bright); text-decoration: none; }
a:hover { text-decoration: underline; }
header { background: var(--surface); border-bottom: 1px solid var(--line); }
.wrap { max-width: 1100px; margin: 0 auto; padding: 0 16px; }
header .wrap { padding-top: 28px; padding-bottom: 24px; }
.eyebrow { color: var(--accent-bright); font: 600 12px/1 "IBM Plex Mono", ui-monospace, monospace; letter-spacing: .12em; text-transform: uppercase; }
h1 { font-size: 28px; margin: 10px 0 8px; font-weight: 600; }
h2 { font-size: 18px; margin: 36px 0 6px; font-weight: 600; }
h3 { font-size: 15px; margin: 0 0 4px; font-weight: 600; }
p { margin: 6px 0; }
.muted { color: var(--muted); }
.facts { display: flex; flex-wrap: wrap; gap: 8px 20px; margin-top: 14px; color: var(--muted); font-size: 13px; }
.facts code { color: var(--text); }
.note { border-left: 3px solid var(--warn); background: var(--elevated); padding: 10px 14px; margin: 16px 0 0; color: var(--muted); }
.grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(320px, 1fr)); gap: 14px; margin-top: 14px; }
.card { background: var(--surface); border: 1px solid var(--line); padding: 16px; min-width: 0; }
.card .url { display: block; font: 13px/1.4 "IBM Plex Mono", ui-monospace, monospace; margin: 2px 0 8px; overflow-wrap: anywhere; }
.links { list-style: none; padding: 0; margin: 8px 0 0; }
.links li { margin: 4px 0; overflow-wrap: anywhere; }
.links li span { color: var(--muted); }
.tag { display: inline-block; font: 600 11px/1 "IBM Plex Mono", ui-monospace, monospace; color: var(--warn); border: 1px solid var(--line-strong); padding: 3px 6px; margin-left: 6px; vertical-align: 2px; }
.block { position: relative; margin: 10px 0; }
pre { background: var(--elevated); border: 1px solid var(--line); margin: 0; padding: 12px 64px 12px 14px; white-space: pre-wrap; overflow-wrap: anywhere; color: var(--text); }
pre .c { color: var(--dim); }
.copy { position: absolute; top: 6px; right: 6px; background: var(--surface); color: var(--muted); border: 1px solid var(--line-strong); font: 12px/1 "IBM Plex Mono", ui-monospace, monospace; padding: 5px 8px; cursor: pointer; }
.copy:hover { color: var(--text); border-color: var(--accent); }
.steps { margin: 8px 0; padding-left: 22px; }
.steps li { margin: 4px 0; }
.cols { display: grid; grid-template-columns: repeat(auto-fit, minmax(420px, 1fr)); gap: 0 24px; }
.cols > * { min-width: 0; }
footer { margin: 48px 0 32px; color: var(--dim); font-size: 13px; }
@media (max-width: 520px) { .grid, .cols { grid-template-columns: 1fr; } h1 { font-size: 24px; } }
</style>
</head>
<body>
<header><div class="wrap">
<div class="eyebrow">statefs &middot; local demo</div>
<h1>Start here</h1>
<p class="muted">This page lists what runs on this kind cluster and how to use it. It is for local development and testing only.</p>
<div class="facts">
<span>kind cluster <code>{{ $name }}</code></span>
<span>context <code>kind-{{ $name }}</code></span>
<span>kubeconfig <code>.statefs/{{ $name }}/kubeconfig</code></span>
<span>helm release <code>{{ .Release.Name }}</code></span>
<span>ingress <code>{{ $b.scheme }}://*.{{ $b.domain }}{{ $b.sfx }}</code></span>
</div>
<p class="note">This page shows no password. Each card gives the command that reads one from the cluster. Run the commands from the root of your statefs checkout. They use the demo's own kubeconfig and context, never your default context.</p>
</div></header>

<main class="wrap">

<h2>Open in your browser</h2>
<div class="grid">
{{- if ne (dig "userConsole" "enabled" true $dir) false }}
<section class="card">
<h3>Home portal (user console)</h3>
<a class="url" href="{{ $home }}/">{{ $home }}</a>
<p>Sign in with SSO. On the mock sign-in page, click <b>Create one</b> to make an account. A new account has no organization. Create one, or redeem an invitation.</p>
{{- if $demo.enabled }}
<p>Or sign in as <code>{{ $demo.adminUsername | default "admin" }}</code>, the admin of the tenant <code>demo</code>, with a password:</p>
<ul class="links"><li><a href="{{ $home }}/signin/key">{{ $home }}/signin/key</a></li></ul>
<div class="block"><pre><code>{{ printf $secretCmd "statefs-demo-admin" }}</code></pre></div>
{{- end }}
</section>
{{- end }}
{{- if ne (dig "console" "enabled" true $dir) false }}
<section class="card">
<h3>Operator console (admin)</h3>
<a class="url" href="{{ $console }}/">{{ $console }}</a>
<p>Groups, members, tenants and namespaces of the whole cluster.</p>
{{- if $opsSecret }}
<p>Sign in as <code>{{ $basic.username | default "ops" }}</code>. The password:</p>
<div class="block"><pre><code>{{ printf $secretCmd $opsSecret }}</code></pre></div>
{{- end }}
</section>
{{- end }}
{{- if $idp.enabled }}
<section class="card">
<h3>Identity provider <span class="tag">MOCK</span></h3>
<a class="url" href="{{ $idpURL }}/.well-known/openid-configuration">{{ $idpURL }}</a>
<p>A local OpenID Connect provider. Only registered users sign in, with their password.</p>
<ul class="links">
<li><a href="{{ $idpURL }}/signup">{{ $idpURL }}/signup</a> <span>make an account</span></li>
<li><a href="{{ $idpURL }}/device">{{ $idpURL }}/device</a> <span>type the code a CLI shows</span></li>
{{- if $idpAdmin }}
<li><a href="{{ $idpURL }}/admin">{{ $idpURL }}/admin</a> <span>users, recent sign-ins, seed export</span></li>
{{- end }}
</ul>
<p>Test user <code>{{ $seedUser }}</code> has a seat in the tenant <code>demo</code>. Its password:</p>
<div class="block"><pre><code>{{ printf $secretCmd "statefs-localdev-idp-seed" }}</code></pre></div>
{{- if $idpAdmin }}
<p>The admin page signs in as <code>admin</code>. Its password:</p>
<div class="block"><pre><code>{{ printf $secretCmd "statefs-localdev-idp-admin" }}</code></pre></div>
{{- end }}
</section>
{{- end }}
<section class="card">
<h3>Directory API</h3>
<a class="url" href="{{ $directory }}/api/v1/version">{{ $directory }}</a>
<p>Sign-in, tenants, namespaces and routes. The CLIs and the clients start here.</p>
<ul class="links">
<li><a href="{{ $directory }}/api/v1/version">/api/v1/version</a> <span>the build</span></li>
<li><a href="{{ $directory }}/auth/providers">/auth/providers</a> <span>the sign-in providers a CLI uses</span></li>
</ul>
</section>
{{- if ne (dig "query" "enabled" true $dir) false }}
<section class="card">
<h3>Query service (SQL)</h3>
{{- $tenants := (dig "query" "tenants" list $dir) | default (list "") }}
{{- range $t := $tenants }}
{{- $q := printf $url (ternary "query" (printf "query-%s" $t) (eq $t "")) }}
<a class="url" href="{{ $q }}/health">{{ $q }}</a>
{{- end }}
<p>Read-only SQL over a namespace, as the table <code>rows</code>. The home portal's SQL editor and <code>statefs export --sql</code> use it.</p>
</section>
{{- end }}
{{- $grp := .Values.group | default dict }}
{{- if and $grp.enabled (ne (dig "ingress" "enabled" true $grp) false) }}
{{- $gdomain := dig "ingress" "domain" $b.domain $grp }}
<section class="card">
<h3>Group members</h3>
<p>Each member has its own host. Only the data plane and <code>/health</code> are public.</p>
<ul class="links">
{{- range $g := ($grp.groups | default (list (dict "name" $.Release.Name))) }}
{{- $n := int ($g.members | default $grp.members | default 3) }}
{{- range $i := until $n }}
{{- $m := printf "%s://%s-%d.%s%s" $b.scheme $g.name $i $gdomain $b.sfx }}
<li><a href="{{ $m }}/health">{{ $m }}/health</a></li>
{{- end }}
{{- end }}
</ul>
</section>
{{- end }}
</div>

<div class="cols">
<section>
<h2>The statefs CLI</h2>
<p class="muted">Install it with <code>make install-cli</code> (from this checkout) or <code>make install-cli-release</code>.</p>
<ol class="steps">
<li>Sign in. The CLI shows a code.</li>
{{- if $idp.enabled }}
<li>Open <a href="{{ $idpURL }}/device">{{ $idpURL }}/device</a>. Type the code. Sign in as <code>{{ $seedUser }}</code>.</li>
{{- end }}
<li>Make a namespace, append rows, read them, and run SQL.</li>
</ol>
<div class="block"><pre><code>statefs login --directory {{ $directory }} \
  --ingress {{ $ingress }} --domain {{ $b.domain }}
statefs whoami

ns=$(statefs create -s demo=hello)
printf 'sym,px\nAAPL,191\nMSFT,415\n' &gt; rows.csv
statefs load -n "$ns" rows.csv        <span class="c"># append the rows</span>
statefs export -n "$ns"               <span class="c"># read them back as CSV</span>
statefs find -s demo=hello

<span class="c"># SQL on the query service (a few seconds after the append)</span>
statefs export -n "$ns" -o avg.parquet \
  --sql 'SELECT sym, avg(px) AS px FROM rows GROUP BY sym'</code></pre></div>
</section>

<section>
<h2>parley</h2>
<p class="muted">Get it from <code>github.com/quantumwake/parley</code>. Two ways to sign in.</p>
{{- if $idp.enabled }}
<h3>Sign in with the identity provider</h3>
<p>The login shows a code. Type it on the <code>/device</code> page, as for the CLI.</p>
<div class="block"><pre><code>parley profile create kind --directory {{ $directory }} \
  --auth oidc --flow device --use
parley login --no-browser
parley whoami
parley create hello --description "my first channel"
parley post hello --text "hello from the kind demo"
parley read hello</code></pre></div>
{{- end }}
{{- if ne (dig "userConsole" "enabled" true $dir) false }}
<h3>Enroll a key</h3>
<ol class="steps">
<li>Sign in to the <a href="{{ $home }}/">home portal</a> as a tenant admin.</li>
<li>Open <b>Members</b>. Add a service member, for example <code>agent-1</code>.</li>
<li>Open <b>Enrollment</b>. Mint an enrollment URL for <code>agent-1</code>.</li>
<li>Enroll with that URL. It works one time, for 15 minutes.</li>
</ol>
<div class="block"><pre><code>parley profile create kind-key --directory {{ $directory }} --use
parley enroll '&lt;enrollment URL&gt;'
parley whoami</code></pre></div>
{{- end }}
</section>
</div>

<h2>Look at the cluster</h2>
<div class="cols">
<div class="block"><pre><code><span class="c"># the pods, and the logs of each part</span>
{{ $kc }} get pods
{{ $kc }} logs deploy/{{ $dirName }} --tail=50
{{- if $idp.enabled }}
{{ $kc }} logs deploy/statefs-localdev-idp --tail=50
{{- end }}
{{- if $grp.enabled }}
{{- with first ($grp.groups | default (list (dict "name" .Release.Name))) }}
{{ $kc }} logs {{ .name }}-0 --tail=50
{{- end }}
{{- end }}</code></pre></div>
<div class="block"><pre><code><span class="c"># the URLs, their status and the passwords</span>
make show{{ $mk }} PASSWORDS=1
<span class="c"># prove it works: sign in, append, read, SQL</span>
make check{{ $mk }}
<span class="c"># delete the cluster and its .statefs/{{ $name }} folder</span>
make down{{ $mk }}</code></pre></div>
</div>
{{- if ne $b.sfx "" }}
<p class="muted">In a codespace or on a remote machine: forward port {{ $b.port }} to port {{ $b.port }} on your machine. Then open <a href="{{ $start }}/">{{ $start }}</a> there. Your browser sends every <code>*.{{ $b.domain }}</code> name to that port.</p>
{{- end }}
<p class="muted">Browsers send <code>*.localhost</code> to your machine. curl and other tools need <code>--resolve &lt;host&gt;:{{ $b.port }}:127.0.0.1</code>, or the names in <code>/etc/hosts</code>.</p>

<h2>Read more</h2>
<p class="muted">These files are in your statefs checkout.</p>
<ul class="links">
<li><code>INSTALL.md</code> <span>install, look around, tear down, Codespaces</span></li>
<li><code>deploy/README.md</code> <span>the kind demo and the charts</span></li>
<li><code>docs/guides/local-dev-idp.md</code> <span>the mock identity provider: users, tokens, the admin page</span></li>
<li><code>cli/README.md</code> <span>the statefs and statefs-admin CLIs</span></li>
<li><code>clients/python/README.md</code> <span>the Python client</span></li>
<li><code>deploy/charts/statefs/README.md</code> <span>the chart's values, secrets and this page</span></li>
</ul>

<footer>Made by the statefs Helm chart (<code>startPage.enabled</code>, local development only). The values of this release fill in each URL.</footer>
</main>
<script>
document.querySelectorAll('.block pre').forEach(function (pre) {
  var b = document.createElement('button');
  b.className = 'copy'; b.type = 'button'; b.textContent = 'copy';
  b.addEventListener('click', function () {
    var text = pre.innerText.replace(/[ \t]+# .*$/gm, '');
    var done = function () { b.textContent = 'copied'; setTimeout(function () { b.textContent = 'copy'; }, 1200); };
    if (navigator.clipboard && window.isSecureContext) { navigator.clipboard.writeText(text).then(done); return; }
    var t = document.createElement('textarea'); t.value = text; document.body.appendChild(t); t.select();
    try { document.execCommand('copy'); done(); } finally { document.body.removeChild(t); }
  });
  pre.parentNode.appendChild(b);
});
</script>
</body>
</html>
{{- end -}}
