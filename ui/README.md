# statefs operator console

The operator console of a statefs cluster. It is a React and Vite app. It uses the shared look of `@quantumwake/terminal-ux-components` (shell, themes, dialogs) and draws the cluster with `@quantumwake/kgraph` and `@quantumwake/kgraph-extended`.

## Pages

| Page | What it shows |
|---|---|
| Topology | The directory, the replication groups and their members on a canvas. Hover a node to see what it depends on and what depends on it. Click a group to open its row on the Health page. Click the directory to open the cluster inspector. |
| Health | Requests, latency, replication and resource charts, the groups table (a group opens under its row), a state lookup and the event log. |
| Namespaces | Browse namespaces, see their indexes, and move them between tenancies. |
| Tenants | Tenants, and the members of each (a member opens under its row, with its credentials). |
| Applications | Applications and their keys (an application opens under its row). |

The topology:

- Each group is a frame that folds. With more than 12 groups, every group starts folded.
- A replication edge runs from the primary to each replica. Its colour is the replica's lag. Dots move along it while the primary takes writes.
- The Namespaces switch shows the largest namespaces of each open group.
- The layout menu has seven layouts. With 5 or more groups, the default is a grid in the shape of the canvas, with the groups that need attention first.

Lists open in place: a click, Enter or Space opens a row under itself, and several can be open. A link names a row: `#/health/<group>`, `#/tenants/<slug>/<username>`, `#/applications/<name>`, `#/namespaces/<id>`. Pictures: `npm run build`, then `node mock/shot-lists.mjs <folder>` (needs `npm install --no-save playwright`); see [docs/images/operator-console-lists](../docs/images/operator-console-lists).

Every change to the cluster (cordon, uncordon, evict, promote, and the tenant and namespace changes) opens a dialog first. The theme switch is in the top bar. The console saves the theme, the layout and the Namespaces switch in this browser only.

## Run it

```bash
npm ci
npm run dev        # proxies /api to http://localhost:9000; set CLUSTER_PROXY to change it
npm test
npm run build
```

To run against a mock directory, start `node mock/server.mjs` (port 9000). Set `MOCK_GROUPS=60` to add groups, up to 60 in all, for the large-cluster view.

The container image serves the build with nginx, which proxies `/api` to the directory. See [docs/cluster/ARCHITECTURE.md](../docs/cluster/ARCHITECTURE.md) for the cluster.
