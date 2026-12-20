# Security policy

## Reporting a vulnerability

Please report security problems **privately**, through GitHub:

1. Open the repository's **Security** tab.
2. Choose **Report a vulnerability**.
3. Describe the problem and how to reproduce it.

If the **Security** tab shows no **Report a vulnerability** button, or you
cannot use GitHub, email **support@quantumwake.io** with "security" in
the subject.

Do not open a public issue, pull request or discussion for a vulnerability.
A private report reaches the maintainers only, and we can work on a fix
with you in the same place before anything is public.

A useful report says:

- what an attacker can do, and what they need first (no account, a tenant
  member, a tenant admin, an application key, the operator credential);
- the version or commit, and how statefs was deployed (embedded engine,
  the kind demo, the Helm charts);
- the steps, request or code that shows it.

## What is in scope

Everything in this repository, as we ship it:

- the engine ([`pkg/`](pkg)), the group member ([`node/`](node)), the directory
  ([`cluster/`](cluster)), the query service ([`query/`](query)) and the stream proxy
  ([`proxy/`](proxy));
- sign-in, the token exchange, tickets, and the boundary between tenants:
  anything that lets one tenant, application or identity read or change
  another's data, or act with more rights than it was given;
- the Go and Python clients, and the CLIs ([`cli/`](cli));
- the operator and tenant consoles ([`ui/`](ui), [`user-ui/`](user-ui));
- the Helm charts and Dockerfiles under [`deploy/`](deploy), where their defaults are
  unsafe.

Not in scope:

- deployments that other people run, including hosted services built on
  statefs: report those to whoever runs them;
- the kind demo's development-only shortcuts, such as its mock identity
  provider and fixed demo passwords, which are meant for a laptop and say
  so;
- problems in third-party dependencies, unless statefs uses the dependency
  in a way that makes it exploitable (please report the dependency itself
  upstream);
- findings from automated scanners with no demonstrated impact, and denial
  of service that needs the operator's own credentials.

If you are not sure, report it anyway.

## Deployment requirements

- The replica feed port (`FEED_PORT`, gRPC between members) has no
  authentication and no TLS. Isolate it with a NetworkPolicy, so that only
  the members of the same group, the members of the other groups that a
  namespace can move from (a move between groups copies from the source
  leader's feed), and the query service can reach it. The `statefs-group`
  chart renders this policy with `networkPolicy.enabled: true` (list the
  other groups in `networkPolicy.feedFromGroups`); see its README.
- In the charts, members call the directory (`DIRECTORY_URL`) over plain HTTP.
  Run that connection on a trusted network, or put TLS on it.
- The operator console's pod sends the cluster credential on every request
  it proxies. Set `console.networkPolicy.enabled: true` (in the `statefs` chart, `directory.console.networkPolicy.enabled`), with a CNI that
  enforces NetworkPolicy, so that only the ingress controller can reach
  it.

## What to expect

- We confirm we received the report within **3 working days**.
- Within **10 working days** we tell you whether we can reproduce it and
  how serious we think it is.
- We keep you updated until it is fixed, and agree with you when to
  publish. We aim to fix serious problems within 90 days.
- We publish a GitHub security advisory with the fix, and credit you there
  unless you would rather not be named.

statefs is 0.x: fixes go into the next release, not into older versions.
Please give us a reasonable chance to fix a problem before you disclose it,
and do not access, change or delete other people's data while testing.

## Security review IDs

Code comments and docs cite security reviews as SR-NN (for example,
SR-27). These reviews are not public. They can describe weaknesses,
including weaknesses that are fixed. Do not ask for a review by its ID.

To report a weakness, use the private report in
[Reporting a vulnerability](#reporting-a-vulnerability).
