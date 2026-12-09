"""make-layers.py: writes the "namespaces in layers" figures, ten SVG files.

    python3 docs/images/make-layers.py docs/images

Four drawings of what statefs holds, each in light and dark:

  layers-a   the organization map: identities, namespaces by kind with their
             owner and grants, and what every namespace is underneath. The
             README shows it; layers-a-tall-* is the same drawing for phones.
  layers-b   who one post wakes: to everyone, to one identity, to one session
             (parley's addressing).
  layers-c   the strata, from the organization down to a Parquet block, with
             one row's path.
  layers-d   the zoom: an organization, one namespace, what holds it.

The colours, type and marks are the wake figure's (make-wake.py). Like it,
the files are SVG, CSS and SMIL only, with no script, so they animate inside
an <img> on GitHub, on one slow loop. Every animated mark starts hidden or
in its resting state, so a viewer that does not animate shows a complete
drawing. With prefers-reduced-motion the moving marks are hidden and a still
frame shows.

Every label is taken from the code or a doc that cites code:
  namespace kinds   user-ui/src/lib/kinds.js (docs/developers/namespace-kinds.md);
                    parley pkg/naming (naming.go, class.go)
  identity kinds    person, agent, service, application (cluster/pkg/api/identity.go)
  owner, grants     the owner is the creator; a grant is read or write
                    (docs/cluster/PERMISSIONS.md §1, §5)
  _by               node/cmd/statefs-member/stamp.go
  addressing        parley pkg/plugin/shared.go (addressesMe, holdsTurn) and
                    its docs/guides/01_sessions.md
  session records   parley naming.AgentLogName: <agent>/<started>/<slug>#<tag>
"""
import sys

OUT = sys.argv[1] if len(sys.argv) > 1 else "."

THEMES = {
    "light": dict(ground="#fbfbf8", card="#d9d9d2", ink="#161614", muted="#5b5b55", line="#cfcfc7",
                  accent="#e1f038", hot="#b8c800", rim="#161614", tint="#f1f1ea"),
    "dark": dict(ground="#161614", card="#2e2e2a", ink="#f1f1ec", muted="#b5b5ac", line="#3d3d38",
                 accent="#e1f038", hot="#e1f038", rim="#f1f1ec", tint="#1f1f1c"),
}

KIND = {"write": ("dw", 5), "wake": ("dr", 4.5)}  # dot class, radius

SANS = "ui-sans-serif,-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif"
MONO = "ui-monospace,SFMono-Regular,Menlo,Consolas,monospace"


def f(v):
    s = f"{v:.2f}".rstrip("0").rstrip(".")
    return s if s else "0"


def esc(s):
    return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


class Svg:
    def __init__(self, sz, period=8.0):
        self.parts = []
        self.sz = sz  # (title, sub, mono) font sizes
        self.period = period  # one loop of the animation, seconds
        self.routes = {}  # id -> path a dot moves on
        self.flow = []  # animated marks, hidden with reduced motion
        self.still = []  # the still frame's marks, shown only with reduced motion

    # -- animation -------------------------------------------------------
    def _times(self, t0, t1, fade=0.25):
        P = self.period
        a, b, e = t0 / P, t1 / P, fade / P
        return a, b, e

    def dot(self, rid, d, t0, t1, kind="write"):
        """A dot that moves along d from t0 to t1 (seconds into the loop)."""
        self.routes[rid] = d
        cls, rad = KIND[kind]
        a, b, _ = self._times(t0, t1)
        fade = 0.12 / self.period
        P = f(self.period)
        self.flow.append(
            f'<circle r="{rad}" class="{cls}" opacity="0">'
            f'<animateMotion dur="{P}s" repeatCount="indefinite" calcMode="spline" '
            f'keyPoints="0;0;1;1" keyTimes="0;{a:.4f};{b:.4f};1" keySplines="0 0 1 1;.45 0 .35 1;0 0 1 1">'
            f'<mpath xlink:href="#w-{rid}"/></animateMotion>'
            f'<animate attributeName="opacity" dur="{P}s" repeatCount="indefinite" values="0;0;1;1;0;0" '
            f'keyTimes="0;{a:.4f};{a + fade:.4f};{b - fade:.4f};{b:.4f};1"/></circle>')

    def pulse(self, x, y, w, h, t0, t1, rx=4):
        """An accent outline that fades in at t0 and out by t1."""
        a, b, e = self._times(t0, t1)
        P = f(self.period)
        self.flow.append(
            f'<rect x="{f(x)}" y="{f(y)}" width="{f(w)}" height="{f(h)}" rx="{rx}" class="hl" opacity="0">'
            f'<animate attributeName="opacity" dur="{P}s" repeatCount="indefinite" values="0;0;1;1;0;0" '
            f'keyTimes="0;{a:.4f};{a + e:.4f};{b - e:.4f};{b:.4f};1"/></rect>')

    def fade_in(self, inner, t0, t1, still=True):
        """Marks that show from t0 to t1. With still=True they are part of the
        still frame: shown in full when nothing animates and with reduced
        motion. With still=False they show only while the loop runs."""
        a, b, e = self._times(t0, t1, 0.4)
        P = f(self.period)
        base = "" if still else ' opacity="0"'
        self.flow.append(
            f'<g{base}><animate attributeName="opacity" dur="{P}s" repeatCount="indefinite" values="0;0;1;1;0;0" '
            f'keyTimes="0;{a:.4f};{a + e:.4f};{b - e:.4f};{b:.4f};1"/>{inner}</g>')
        if still:
            self.still.append(inner)

    def still_dot(self, x, y, kind="write"):
        cls, rad = KIND[kind]
        self.still.append(f'<circle cx="{f(x)}" cy="{f(y)}" r="{rad}" class="{cls}"/>')

    def add(self, s):
        self.parts.append(s)

    def rect(self, x, y, w, h, cls="bx", rx=4):
        self.add(f'<rect x="{f(x)}" y="{f(y)}" width="{f(w)}" height="{f(h)}" rx="{rx}" class="{cls}"/>')

    def text(self, x, y, s, cls="sb", anchor=None):
        a = f' text-anchor="{anchor}"' if anchor else ""
        self.add(f'<text x="{f(x)}" y="{f(y)}" class="{cls}"{a}>{esc(s)}</text>')

    def spans(self, x, y, pieces, anchor=None):
        """One line of mixed type: pieces = [(text, cls), ...]."""
        a = f' text-anchor="{anchor}"' if anchor else ""
        inner = "".join(f'<tspan class="{c}">{esc(t)}</tspan>' for t, c in pieces)
        self.add(f'<text x="{f(x)}" y="{f(y)}"{a}>{inner}</text>')

    def path(self, d, cls="ln"):
        self.add(f'<path d="{d}" class="{cls}"/>')

    def head(self, x, y, dr, hot=False):
        tri = {
            "right": f"{f(x)},{f(y)} {f(x - 7)},{f(y - 4)} {f(x - 7)},{f(y + 4)}",
            "left": f"{f(x)},{f(y)} {f(x + 7)},{f(y - 4)} {f(x + 7)},{f(y + 4)}",
            "down": f"{f(x)},{f(y)} {f(x - 4)},{f(y - 7)} {f(x + 4)},{f(y - 7)}",
            "up": f"{f(x)},{f(y)} {f(x - 4)},{f(y + 7)} {f(x + 4)},{f(y + 7)}",
        }[dr]
        self.add(f'<polygon points="{tri}" class="{"ah" if hot else "ar"}"/>')

    def arrow(self, d, end, kind="line"):
        cls = {"hot": "ht", "dashed": "dl", "line": "ln"}[kind]
        self.path(d, cls)
        self.head(*end, hot=(kind == "hot"))

    def chip(self, x, y, w, label, hot=False, mono=True, h=26, sub=None):
        """A small rounded label: a namespace, a session, a row."""
        self.rect(x, y, w, h, "ch" if hot else "cp", 3)
        cls = ("mk" if mono else "kk") if hot else ("mi" if mono else "rl")
        self.text(x + 9, y + h / 2 + 4.5, label, cls)
        if sub:
            self.text(x + w - 9, y + h / 2 + 4.5, sub, "mk" if hot else "mn", "end")


def style(th, sz):
    t, s, m = sz
    return f"""<style>
.bg{{fill:{th['ground']};stroke:{th['card']};stroke-width:1}}
.bx{{fill:{th['ground']};stroke:{th['line']};stroke-width:1}}
.bs{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.25}}
.tn{{fill:{th['tint']};stroke:{th['line']};stroke-width:1}}
.og{{fill:none;stroke:{th['ink']};stroke-width:1.25;stroke-dasharray:6 4}}
.cp{{fill:{th['ground']};stroke:{th['line']};stroke-width:1}}
.ch{{fill:{th['accent']};stroke:{th['rim']};stroke-width:{'1' if th is THEMES['light'] else '0'}}}
.nw{{fill:{th['accent']}}}
text{{font-family:{SANS}}}
.tt{{fill:{th['ink']};font-size:{t}px;font-weight:700}}
.sb{{fill:{th['muted']};font-size:{s}px}}
.rl{{fill:{th['ink']};font-size:{s}px;font-weight:700}}
.kk{{fill:#161614;font-size:{s}px;font-weight:700}}
.mn{{fill:{th['muted']};font-size:{m}px;font-family:{MONO}}}
.mi{{fill:{th['ink']};font-size:{m}px;font-family:{MONO}}}
.mk{{fill:#161614;font-size:{m}px;font-family:{MONO}}}
.ln{{stroke:{th['muted']};stroke-width:1;fill:none}}
.dl{{stroke:{th['muted']};stroke-width:1;fill:none;stroke-dasharray:4 4}}
.ht{{stroke:{th['hot']};stroke-width:2.5;fill:none}}
.ar{{fill:{th['muted']}}}
.ah{{fill:{th['hot']}}}
.dw{{fill:{th['accent']};stroke:{th['rim']};stroke-width:{'1' if th is THEMES['light'] else '0'}}}
.dr{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.5}}
.hl{{fill:none;stroke:{th['hot']};stroke-width:2.5}}
.still{{display:none}}
@media (prefers-reduced-motion:reduce){{.flow{{display:none}}.still{{display:inline}}}}
</style>"""


def render(th, svg, w, h, title, desc, pad=20):
    vb = f"{-pad} {-pad} {w} {h}"
    head = (f'<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" '
            f'viewBox="{vb}" width="{w}" height="{h}" '
            f'role="img" aria-labelledby="t d"><title id="t">{esc(title)}</title><desc id="d">{esc(desc)}</desc>')
    bg = f'<rect x="{-pad + 0.5}" y="{-pad + 0.5}" width="{w - 1}" height="{h - 1}" rx="12" class="bg"/>'
    defs = "<defs>" + "".join(f'<path id="w-{k}" d="{v}"/>' for k, v in svg.routes.items()) + "</defs>"
    return (head + style(th, svg.sz) + defs + bg + "\n" + "\n".join(svg.parts) + "\n"
            + '<g class="still">' + "".join(svg.still) + "</g>"
            + '<g class="flow">' + "".join(svg.flow) + "</g></svg>\n")


# ---------------------------------------------------------------------------
# Option A: the organization map. One organization holds identities (left)
# and namespaces by kind (right); a session's own record sits beside it.
# Below the wall: what every namespace is underneath.

A_DESC = ("An organization, acme, holds identities and namespaces. Identities: a person, dana; an agent, "
          "triage-agent, that runs two sessions with the handles reviewer and builder; a service, refund-svc. "
          "Namespaces come in three kinds: channels, where many identities write by grant (support: owner dana, "
          "write triage-agent and refund-svc); activity logs, including one session record per agent session, "
          "written by that session alone; and data, such as orders, owned by refund-svc and readable by dana. "
          "In support, refund-svc posts a request; the row goes down the open live tails, and dana and both "
          "sessions of triage-agent wake. The session reviewer claims it, and refund-svc wakes on the claim. "
          "Underneath, every namespace is the same thing: an ordered log whose rows carry the writer the member "
          "stamped, kept in a write-ahead log, sealed into Parquet blocks on local disk and S3, and read with "
          "SQL. One member group holds each namespace: a primary orders the appends and replicas follow. The "
          "directory places namespaces and carries no data.")


def under_strip(svg, x, y, w, compact=False):
    """Every namespace, underneath: log -> WAL -> Parquet -> disk/S3, SQL; group."""
    svg.text(x, y, "every namespace, underneath", "tt")
    y += 18
    bh = 92
    cols = [
        ("ordered log", ["one position per row", "_by stamped by the member"], 214),
        ("write-ahead log", ["fsync on a sync append"], 180),
        ("Parquet blocks", ["sealed from the log"], 146),
        ("local disk · S3", ["blocks tiered to S3"], 146),
        ("SQL", ["DuckDB reads the blocks", "and the log tail"], 192),
    ]
    gap = (w - sum(c[2] for c in cols)) / (len(cols) - 1)
    cx = x
    boxes, gaps = [], []
    for i, (title, lines, cw) in enumerate(cols):
        strong = i == 0
        boxes.append((cx, y, cw, bh))
        svg.rect(cx, y, cw, bh, "bs" if strong else "bx")
        svg.text(cx + 12, y + 26, title, "rl")
        for j, line in enumerate(lines):
            cls = "mn" if line.startswith("_by") else "sb"
            if line.startswith("_by"):
                svg.spans(cx + 12, y + 50 + j * 20, [("_by", "mi"), (" stamped by the member", "sb")])
            else:
                svg.text(cx + 12, y + 50 + j * 20, line, cls)
        if i < len(cols) - 1:
            ax = cx + cw
            hot = i < 3
            svg.arrow(f"M {f(ax)} {f(y + bh / 2)} H {f(ax + gap - 6)}", (ax + gap, y + bh / 2, "right"),
                      "hot" if hot else "line")
            gaps.append(f"M {f(ax)} {f(y + bh / 2)} H {f(ax + gap)}")
        cx += cw + gap
    return y + bh, boxes, gaps


def strip_motion(svg, boxes, gaps, t0, step):
    """A row moves along the strip: each box lights in turn, a dot crosses each gap."""
    for i, (x, y, w, h) in enumerate(boxes):
        a = t0 + i * step
        svg.pulse(x, y, w, h, a, a + step + 0.2)
        if i < len(gaps):
            svg.dot(f"strip{i}", gaps[i], a + step - 0.35, a + step + 0.15, "wake" if i == len(gaps) - 1 else "write")


# The channel beat (option A, wide and tall). refund-svc, which holds write on
# support, posts a request: parley's post.request, addressed to nobody. The row
# goes down the open live tails. dana's terminal is a viewer and wakes for every
# post; an agent session wakes for an open request, so both sessions of
# triage-agent wake (parley holdsTurn, docs/guides/01_sessions.md). reviewer
# then claims it (post.claim, a reply to the request), and refund-svc wakes on
# the reply to its post. The still frame shows the request in support and the
# three readers it woke; the claim shows only while the loop runs.
BEAT = dict(req=(0.3, 1.4), req_chip=1.3, wake=(1.6, 2.5), woken=(2.4, 5.8), claim=(3.0, 4.0),
            claim_chip=3.9, wake_back=(4.2, 5.0), back_woken=(4.9, 6.6), end=13.6)


def wake_mark(x, y, w, h, base):
    """An accent 'wakes' tag."""
    return (f'<rect x="{f(x)}" y="{f(y)}" width="{f(w)}" height="{f(h)}" rx="3" class="ch"/>'
            f'<text x="{f(x + w / 2)}" y="{f(y + base)}" class="kk" text-anchor="middle">wakes</text>')


def session_woken(x, y, w, h, handle, base):
    """A session chip, lit, with 'wakes' where its host name was."""
    return (f'<rect x="{f(x)}" y="{f(y)}" width="{f(w)}" height="{f(h)}" rx="3" class="ch"/>'
            f'<text x="{f(x + 10)}" y="{f(y + base)}"><tspan class="mk">session </tspan>'
            f'<tspan class="mk">{handle}</tspan></text>'
            f'<text x="{f(x + w - 10)}" y="{f(y + base)}" class="kk" text-anchor="end">wakes</text>')


def post_chip(x, y, w, h, kind, base):
    """A new row's kind, shown inside the channel it landed in."""
    return (f'<rect x="{f(x)}" y="{f(y)}" width="{f(w)}" height="{f(h)}" rx="3" class="ch"/>'
            f'<text x="{f(x + 9)}" y="{f(y + base)}" class="mk">{kind}</text>')


def channel_beat(svg, g):
    """g: request/claim chip boxes, the reader boxes, and the routes between them."""
    b = BEAT
    svg.dot("req", g["r_req"], *b["req"])
    svg.fade_in(post_chip(*g["c_req"], "request", g["chip_base"]), b["req_chip"], b["end"])
    for k, (rid, d) in enumerate(g["r_wake"]):
        svg.dot(rid, d, b["wake"][0] + k * 0.08, b["wake"][1] + k * 0.08, "wake")
    svg.fade_in(wake_mark(*g["m_dana"], g["mark_base"]), *b["woken"])
    for handle, box in g["sessions"]:
        svg.fade_in(session_woken(*box, handle, g["sess_base"]), *b["woken"])
    svg.dot("claim", g["r_claim"], *b["claim"])
    svg.fade_in(post_chip(*g["c_claim"], "claim", g["chip_base"]), b["claim_chip"], b["end"], still=False)
    svg.dot("back", g["r_back"], *b["wake_back"], "wake")
    svg.fade_in(wake_mark(*g["m_svc"], g["mark_base"]), *b["back_woken"], still=False)


def legend(svg, x, y, step):
    for i, (kind, label) in enumerate((("write", "a post: an append"), ("wake", "a row down a live tail: wake"))):
        cls, rad = KIND[kind]
        xx = x + i * step
        svg.add(f'<circle cx="{f(xx + 6)}" cy="{f(y - 4)}" r="{rad}" class="{cls}"/>')
        svg.text(xx + 20, y, label)


def option_a(th):
    sz = (17, 14, 13)
    svg = Svg(sz, period=14.0)
    W = 1000
    # the organization wall
    oy, oh = 0, 444
    svg.rect(0, oy, W, oh, "og", 8)
    svg.spans(18, oy + 30, [("organization ", "tt"), ("acme", "mi")])
    svg.text(W - 18, oy + 30, "a tenant · grants stay inside it", "sb", "end")

    # identities, left
    ix, iw = 18, 262
    svg.text(ix, 74, "identities", "rl")
    # rows of the right side, so each identity sits beside what it writes
    rows = [96, 202, 352]  # top of each row (the agent row starts 18 above)

    # person
    y = rows[0]
    svg.rect(ix, y, iw, 74, "bx")
    svg.spans(ix + 14, y + 28, [("person ", "tt"), ("dana", "mi")])
    svg.text(ix + 14, y + 52, "a terminal tab: a viewer")

    # agent, two sessions
    y = rows[1] - 18
    ah_ = 138
    svg.rect(ix, y, iw, ah_, "bs")
    svg.spans(ix + 14, y + 28, [("agent ", "tt"), ("triage-agent", "mi")])
    svg.text(ix + 14, y + 50, "one identity, many sessions")
    sess = [("reviewer", "Claude Code"), ("builder", "Codex")]
    s_y = [y + 64, y + 100]
    for (handle, host), sy in zip(sess, s_y):
        svg.rect(ix + 14, sy, iw - 28, 28, "cp", 3)
        svg.spans(ix + 24, sy + 19, [("session ", "sb"), (handle, "mi")])
        svg.text(ix + iw - 24, sy + 19, host, "sb", "end")

    # service
    y = rows[2]
    svg.rect(ix, y, iw, 74, "bx")
    svg.spans(ix + 14, y + 28, [("service ", "tt"), ("refund-svc", "mi")])
    svg.text(ix + 14, y + 52, "a worker with a key")

    # namespaces, right: one row per kind
    nx = 318
    LC = 168  # the kind label column
    nw = W - nx - 18
    svg.text(nx, 74, "namespaces, by kind", "rl")
    svg.text(W - 18, 74, "each: an owner, plus grants read | write", "sb", "end")

    # row 1: channels
    y = rows[0]
    svg.rect(nx, y, nw, 74, "tn")
    svg.text(nx + 14, y + 26, "channel", "rl")
    svg.text(nx + 14, y + 46, "many writers", "sb")
    cx = nx + LC
    svg.rect(cx, y + 10, 330, 54, "bs", 3)
    svg.text(cx + 12, y + 31, "support", "mi")
    svg.spans(cx + 12, y + 52, [("owner ", "sb"), ("dana", "mi"), (" · write ", "sb"),
                                ("triage-agent", "mi"), (", ", "sb"), ("refund-svc", "mi")])
    svg.rect(cx + 342, y + 10, nw - LC - 342 - 12, 54, "bx", 3)
    svg.text(cx + 354, y + 31, "incidents", "mi")
    svg.text(cx + 354, y + 52, "another channel", "sb")

    # row 2: activity logs (session records)
    y = rows[1] - 18
    svg.rect(nx, y, nw, ah_, "tn")
    svg.text(nx + 14, y + 26, "activity log", "rl")
    svg.text(nx + 14, y + 46, "one actor's record", "sb")
    cx = nx + LC
    recw = 270
    for k, ((handle, _), sy) in enumerate(zip(sess, s_y)):
        tag = "6f1c2a4e" if handle == "reviewer" else "9b3d4c2e"
        svg.rect(cx, sy, recw, 28, "cp", 3)
        svg.text(cx + 10, sy + 19, f"triage-agent/…/helpdesk#{tag}", "mi")
        # the session writes its own record
        x0 = ix + iw - 14
        svg.arrow(f"M {f(x0)} {f(sy + 14)} H {f(cx - 7)}", (cx, sy + 14, "right"), "hot")
        # animation: the session lights, a row crosses to its record, the record lights
        t = 6.2 + k * 0.5
        svg.pulse(ix + 14, sy, iw - 28, 28, t, t + 1.6, 3)
        svg.dot(f"rec{k}", f"M {f(x0)} {f(sy + 14)} H {f(cx)}", t + 0.4, t + 1.5)
        svg.pulse(cx, sy, recw, 28, t + 1.3, t + 2.8, 3)
        svg.still_dot((x0 + cx) / 2, sy + 14)
    svg.text(cx, y + 26, "one session record per agent session", "sb")
    lx = cx + recw + 12
    svg.rect(lx, s_y[0], nw - LC - recw - 12 - 12, 64, "cp", 3)
    svg.text(lx + 10, s_y[0] + 20, "an app's logs", "sb")
    svg.text(lx + 10, s_y[0] + 40, "or traces", "sb")
    svg.text(lx + 10, s_y[0] + 58, "kind: log", "mn")

    # row 3: data
    y = rows[2]
    svg.rect(nx, y, nw, 74, "tn")
    svg.text(nx + 14, y + 26, "data", "rl")
    svg.text(nx + 14, y + 46, "anything else", "sb")
    cx = nx + LC
    svg.rect(cx, y + 10, 330, 54, "bx", 3)
    svg.text(cx + 12, y + 31, "orders", "mi")
    svg.spans(cx + 12, y + 52, [("owner ", "sb"), ("refund-svc", "mi"), (" · read ", "sb"), ("dana", "mi")])
    svg.rect(cx + 342, y + 10, nw - LC - 342 - 12, 54, "bx", 3)
    svg.text(cx + 354, y + 31, "metrics", "mi")
    svg.text(cx + 354, y + 52, "more data", "sb")

    # a line from the organization down to what is underneath
    by, boxes, gaps = under_strip(svg, 0, oh + 44, W)
    strip_motion(svg, boxes, gaps, 8.6, 0.95)

    # the channel beat: a lane between the two columns (x 299) and between the
    # channel and activity-log rows (y 177) carries the dots
    lx_, ly_ = 299, 177
    sup_x, sup_b = 486, 160  # the support card's left edge and bottom
    p_mid = rows[0] + 37  # dana's box, middle
    v_mid = rows[2] + 37  # refund-svc's box, middle
    s_in = [sy + 7 for sy in s_y]  # into a session chip, above its record arrow
    xr, xc = 650, 730  # where the request and the claim enter support
    right = ix + iw
    chip_r = ix + iw - 14
    channel_beat(svg, dict(
        r_req=f"M {right} {v_mid} H {lx_} V {ly_} H {xr} V {sup_b}",
        c_req=(640, 113, 73, 20), c_claim=(721, 113, 57, 20), chip_base=14.5,
        r_wake=[("wd", f"M {xr} {sup_b} V {ly_} H {lx_} V {p_mid} H {right}")]
        + [(f"ws{k}", f"M {xr} {sup_b} V {ly_} H {lx_} V {f(si)} H {chip_r}") for k, si in enumerate(s_in)],
        m_dana=(ix + iw - 66, rows[0] + 10, 54, 22), m_svc=(ix + iw - 66, rows[2] + 10, 54, 22), mark_base=16,
        sessions=[(h, (ix + 14, sy, iw - 28, 28)) for (h, _), sy in zip(sess, s_y)], sess_base=19,
        r_claim=f"M {chip_r} {f(s_in[0])} H {lx_} V {ly_} H {xc} V {sup_b}",
        r_back=f"M {xc} {sup_b} V {ly_} H {lx_} V {v_mid} H {right}",
    ))

    svg.text(0, by + 30, "One member group holds each namespace: a primary orders the appends and its replicas "
             "follow. The directory places it and carries no data.", "sb")
    legend(svg, 0, by + 58, 220)
    H = by + 58 + 26 + 40
    return render(th, svg, 1040, H, "statefs: an organization, its identities and namespaces", A_DESC)


def option_a_tall(th):
    sz = (16, 13, 11.5)
    svg = Svg(sz, period=14.0)
    W = 360
    svg.rect(0, 0, W, 700, "og", 8)
    svg.spans(14, 28, [("organization ", "tt"), ("acme", "mi")])
    svg.text(14, 48, "a tenant · grants stay inside it")

    y = 74
    svg.text(14, y, "identities", "rl")
    y += 12
    person_y = y
    svg.rect(14, y, W - 28, 50, "bx")
    svg.spans(26, y + 22, [("person ", "tt"), ("dana", "mi")])
    svg.text(26, y + 41, "a terminal tab")
    y += 60
    svg.rect(14, y, W - 28, 118, "bs")
    svg.spans(26, y + 22, [("agent ", "tt"), ("triage-agent", "mi")])
    svg.text(26, y + 41, "one identity, many sessions")
    sess = [("reviewer", "Claude Code", "6f1c2a4e"), ("builder", "Codex", "9b3d4c2e")]
    sess_box = []
    for i, (h, host, _) in enumerate(sess):
        sy = y + 52 + i * 32
        sess_box.append((26, sy, W - 52, 26))
        svg.rect(26, sy, W - 52, 26, "cp", 3)
        svg.spans(36, sy + 17, [("session ", "sb"), (h, "mi")])
        svg.text(W - 36, sy + 17, host, "sb", "end")
    y += 128
    service_y = y
    svg.rect(14, y, W - 28, 50, "bx")
    svg.spans(26, y + 22, [("service ", "tt"), ("refund-svc", "mi")])
    svg.text(26, y + 41, "a worker with a key")
    y += 76

    svg.text(14, y, "namespaces, by kind", "rl")
    svg.text(14, y + 20, "each: an owner, plus grants read | write")
    y += 32
    blocks = [
        ("channel", "many writers", [("support", "owner dana · write triage-agent, refund-svc")]),
        ("activity log", "one actor's record",
         [("triage-agent/…/helpdesk#6f1c2a4e", "session reviewer's record"),
          ("triage-agent/…/helpdesk#9b3d4c2e", "session builder's record")]),
        ("data", "anything else", [("orders", "owner refund-svc · read dana")]),
    ]
    rec_box = []
    for title, sub, items in blocks:
        bh = 44 + 46 * len(items)
        svg.rect(14, y, W - 28, bh, "tn")
        svg.text(26, y + 22, title, "rl")
        svg.text(W - 26, y + 22, sub, "sb", "end")
        for j, (name, note) in enumerate(items):
            iy = y + 34 + j * 46
            hot = False
            if "#" in name:
                rec_box.append((26, iy, W - 52, 40))
            if name == "support":
                sup_y = iy
            svg.rect(26, iy, W - 52, 40, "ch" if hot else "cp", 3)
            svg.text(36, iy + 17, name, "mk" if hot else "mi")
            svg.text(36, iy + 33, note, "mk" if hot else "sb")
        y += bh + 10
    org_h = y + 4
    svg.parts[0] = f'<rect x="0" y="0" width="{W}" height="{org_h}" rx="8" class="og"/>'

    y = org_h + 40
    svg.text(0, y, "every namespace, underneath", "tt")
    y += 16
    steps = [("ordered log", "_by stamped by the member"), ("write-ahead log", "fsync on a sync append"),
             ("Parquet blocks", "on local disk and S3"), ("SQL", "DuckDB reads blocks and log tail")]
    boxes, gaps = [], []
    for i, (t, s) in enumerate(steps):
        boxes.append((0, y, W, 46))
        svg.rect(0, y, W, 46, "bs" if i == 0 else "bx")
        svg.text(12, y + 20, t, "rl")
        svg.text(12, y + 38, s)
        if i < len(steps) - 1:
            svg.arrow(f"M {W / 2} {y + 46} V {y + 60 - 6}", (W / 2, y + 60, "down"), "hot" if i < 2 else "line")
            gaps.append(f"M {f(W / 2)} {f(y + 46)} V {f(y + 60)}")
        y += 60
    # animation: each session lights, then its own record; then a row goes down the strip
    for k in range(2):
        t = 6.2 + k * 0.5
        svg.pulse(*sess_box[k], t, t + 1.6, 3)
        svg.pulse(*rec_box[k], t + 1.1, t + 2.8, 3)
    strip_motion(svg, boxes, gaps, 8.6, 1.15)
    # the channel beat: the dots run in the gutter right of the boxes (x 353)
    lane, edge, chip_r = W - 7, W - 14, W - 26
    sup_in = sup_y + 20
    p_mid, v_mid = person_y + 25, service_y + 25
    s_in = [b[1] + 13 for b in sess_box]
    channel_beat(svg, dict(
        r_req=f"M {edge} {v_mid} H {lane} V {sup_in} H {chip_r}",
        c_req=(210, sup_y + 5, 64, 16), c_claim=(280, sup_y + 5, 50, 16), chip_base=12,
        r_wake=[("wd", f"M {chip_r} {sup_in} H {lane} V {p_mid} H {edge}")]
        + [(f"ws{k}", f"M {chip_r} {sup_in} H {lane} V {si} H {chip_r}") for k, si in enumerate(s_in)],
        m_dana=(W - 74, person_y + 8, 52, 20), m_svc=(W - 74, service_y + 8, 52, 20), mark_base=14.5,
        sessions=[(h, box) for (h, _, _), box in zip(sess, sess_box)], sess_base=17,
        r_claim=f"M {chip_r} {s_in[0]} H {lane} V {sup_in} H {chip_r}",
        r_back=f"M {chip_r} {sup_in} H {lane} V {v_mid} H {edge}",
    ))
    y += 8
    for line in ("One member group holds each namespace:", "a primary orders the appends, replicas follow.",
                 "The directory places it and carries no data."):
        svg.text(0, y, line)
        y += 20
    y += 10
    for kind, label in (("write", "a post: an append"), ("wake", "a row down a live tail: wake")):
        cls, rad = KIND[kind]
        svg.add(f'<circle cx="6" cy="{y - 4}" r="{rad}" class="{cls}"/>')
        svg.text(20, y, label)
        y += 22
    H = y + 12
    return render(th, svg, 392, H, "statefs: an organization, its identities and namespaces", A_DESC, pad=16)


# ---------------------------------------------------------------------------
# Option B: who one post wakes. Three small multiples of the same channel:
# to everyone, to one identity, to one session's handle.

B_DESC = ("Who one post wakes. dana posts in the channel support, which agent sessions follow: triage-agent runs "
          "the sessions reviewer and builder, and ops-agent runs deployer. Addressed to everyone, the post wakes "
          "all three sessions. Addressed to the identity triage-agent, it wakes reviewer and builder, and "
          "deployer keeps it for its next turn. Addressed to the handle reviewer, it wakes that one session. "
          "Every session sees every post; the address decides who must act. Each agent session also writes its "
          "own session record, a namespace of its own.")


def option_b(th):
    sz = (17, 14, 13)
    svg = Svg(sz, period=9.0)
    W = 1000
    svg.spans(0, 6, [("One post in the channel ", "tt"), ("support", "mi"), (". Who wakes?", "tt")])
    svg.text(0, 30, "Every session that follows the channel receives the post. The address decides which "
             "agent sessions wake to act on it.", "sb")
    panels = [
        ("to everyone", "--to '*'", {"reviewer", "builder", "deployer"}),
        ("to one identity", "--to triage-agent", {"reviewer", "builder"}),
        ("to one session", "--to reviewer", {"reviewer"}),
    ]
    pw, gap = 316, 26
    py = 56
    ph = 380
    for i, (title, cmd, woken) in enumerate(panels):
        px = i * (pw + gap)
        svg.rect(px, py, pw, ph, "bs" if i == 1 else "bx")
        svg.text(px + 14, py + 28, title, "tt")
        svg.text(px + 14, py + 50, f"parley post support {cmd}", "mi")
        # the post
        cy = py + 72
        svg.rect(px + 14, cy, pw - 28, 34, "ch", 3)
        svg.spans(px + 24, cy + 22, [("214  ", "mk"), ("_by ", "mk"), ("dana", "mk")])
        svg.text(px + pw - 24, cy + 22, "request", "mk", "end")
        # trunk
        tx = px + 34
        top = cy + 34
        ids = [("triage-agent", [("reviewer", "Claude Code"), ("builder", "Codex")]),
               ("ops-agent", [("deployer", "Cursor")])]
        y = top + 24
        rows = []
        for ident, sessions in ids:
            idy = y
            whole = ident == "triage-agent" and i == 1
            svg.rect(tx + 18, idy, pw - 14 - 18 - 34, 26 + 34 * len(sessions) + 6, "bs" if whole else "bx", 3)
            svg.spans(tx + 30, idy + 19, [("agent ", "sb"), (ident, "mi")])
            for k, (h, host) in enumerate(sessions):
                sy = idy + 30 + k * 34
                hot = h in woken
                sx = tx + 30
                sw = pw - 14 - 30 - 34 - 12
                svg.rect(sx, sy, sw, 28, "cp", 3)
                svg.spans(sx + 10, sy + 19, [("session ", "sb"), (h, "mi")])
                if not hot:
                    svg.text(sx + sw - 10, sy + 19, "keeps it", "sb", "end")
                else:
                    # animation: the post goes down the trunk, then the session lights and wakes
                    t = 0.6 + i * 2.3
                    svg.dot(f"p{i}{h}", f"M {f(tx)} {f(top)} V {f(sy + 14)} H {f(sx)}", t, t + 0.9, "wake")
                    svg.fade_in(f'<rect x="{f(sx)}" y="{f(sy)}" width="{f(sw)}" height="28" rx="3" class="ch"/>'
                                f'<text x="{f(sx + 10)}" y="{f(sy + 19)}"><tspan class="mk">session </tspan>'
                                f'<tspan class="mk">{h}</tspan></text>'
                                f'<text x="{f(sx + sw - 10)}" y="{f(sy + 19)}" class="kk" text-anchor="end">wakes</text>',
                                t + 0.8, 8.6)
                rows.append(sy + 14)
            y = idy + 26 + 34 * len(sessions) + 6 + 14
        # trunk line from the post down past both identities
        svg.path(f"M {f(tx)} {f(top)} V {f(rows[-1])}", "ln")
        for ry in rows:
            svg.path(f"M {f(tx)} {f(ry)} H {f(tx + 30 - 6)}", "dl")
        # footer: the host each session runs in, and the rule
        foot = {
            0: ["@everyone in the text does the same."],
            1: ["Each session of triage-agent wakes;", "deployer keeps it for its next turn."],
            2: ["A handle names one session.", "triage-agent#6f1c2a4e does too."],
        }[i]
        for j, line in enumerate(foot):
            svg.text(px + 14, py + ph - 36 + j * 20, line)
    y = py + ph + 34
    svg.text(0, y, "Not addressed: an agent session wakes only for an open question or request, or a reply "
             "to its own post. A person's terminal wakes for every post.", "sb")
    y += 22
    svg.spans(0, y, [("Each agent session also writes its own record: a namespace of its own, ", "sb"),
                     ("triage-agent/…/helpdesk#6f1c2a4e", "mi"), (".", "sb")])
    H = y + 20 + 40
    return render(th, svg, 1040, H, "statefs: who one post wakes", B_DESC)


# ---------------------------------------------------------------------------
# Option C: the strata. One band per layer, from the organization down to
# the disk, stepped like the logo's ziggurat. One row's path is marked.

C_DESC = ("The layers of statefs, top to bottom, with one row's path marked. An organization, acme, is a tenant. "
          "Its identities are people, agents and services; an application acts as one of them. One identity "
          "runs many sessions, each with a handle. "
          "Namespaces are channels, session records, activity logs and data; each has an owner and grants read "
          "or write. A namespace is an ordered log; the member stamps each row's writer as _by. One member group "
          "holds the namespace: the primary orders the appends and ships them to its replicas. Rows land in a "
          "write-ahead log, seal into Parquet blocks on local disk and S3, and SQL reads them.")


def option_c(th):
    sz = (17, 14, 13)
    svg = Svg(sz, period=8.0)
    W = 1000
    LW = 160  # label column
    bands = [
        ("organization", "a tenant", None),
        ("identities", "who writes", None),
        ("sessions", "one identity, many", None),
        ("namespaces", "owner · read | write", None),
        ("rows", "one ordered log", None),
        ("member group", "holds the namespace", None),
        ("storage", "and how it is read", None),
    ]
    bh, gap = 58, 8
    step = 16
    n = len(bands)
    trace_x = []
    back = []  # the band rects: drawn under the trace, which is drawn under the chips
    for i, (name, sub, _) in enumerate(bands):
        inset = (n - 1 - i) * step
        x, y, w = inset, i * (bh + gap), W - 2 * inset
        svg.rect(x, y, w, bh, "bs" if i == 3 else "tn")
        back.append(svg.parts.pop())
        svg.text(x + 14, y + 25, name, "rl")
        svg.text(x + 14, y + 45, sub, "sb")
        cx = x + LW
        cy = y + 16
        if i == 0:
            svg.chip(cx, cy, 70, "acme", hot=True)
            svg.text(cx + 84, cy + 18, "Everything below sits inside one organization. Grants stay inside it.")
            trace_x.append(cx + 35)
        elif i == 1:
            items = [("person", "dana", False, 118), ("agent", "triage-agent", True, 172),
                     ("service", "refund-svc", False, 162), ("application", "", False, 196)]
            for kind, nm, hot, cw in items:
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                if kind == "application":
                    svg.spans(cx + 9, cy + 17.5, [("application ", "rl"), ("acts as one", "sb")])
                else:
                    svg.spans(cx + 9, cy + 17.5, [(kind + " ", "mk" if hot else "sb"), (nm, "mk" if hot else "mi")])
                if hot:
                    trace_x.append(cx + cw / 2)
                cx += cw + 10
        elif i == 2:
            items = [("reviewer", "Claude Code", True), ("builder", "Codex", False), ("dana's tab", "terminal", False)]
            for nm, host, hot in items:
                cw = 200 if nm != "dana's tab" else 180
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                svg.text(cx + 9, cy + 17.5, nm, ("mk" if hot else "mi") if nm != "dana's tab" else "sb")
                svg.text(cx + cw - 9, cy + 17.5, host, "mk" if hot else "sb", "end")
                if hot:
                    trace_x.append(cx + cw / 2)
                cx += cw + 10
        elif i == 3:
            items = [("support", "channel", True, 166), ("…#6f1c2a4e", "session record", False, 230),
                     ("app-logs", "activity log", False, 190), ("orders", "data", False, 128)]
            for nm, kind, hot, cw in items:
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                svg.text(cx + 9, cy + 17.5, nm, "mk" if hot else "mi")
                svg.text(cx + cw - 9, cy + 17.5, kind, "mk" if hot else "sb", "end")
                if hot:
                    trace_x.append(cx + cw / 2)
                cx += cw + 10
        elif i == 4:
            rows = [("212", "dana"), ("213", "refund-svc"), ("214", "triage-agent")]
            for pos, by in rows:
                hot = pos == "214"
                cw = 186 if hot else 156
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                svg.spans(cx + 9, cy + 17.5, [(pos + "  ", "mk" if hot else "mn"), ("_by ", "mk" if hot else "mn"),
                                              (by, "mk" if hot else "mi")])
                if hot:
                    trace_x.append(cx + cw / 2)
                cx += cw + 10
            svg.spans(cx + 4, cy + 18, [("_by", "mi"), (": the writer, from the ticket", "sb")])
        elif i == 5:
            items = [("group-a-0", "primary", True), ("group-a-1", "replica", False), ("group-a-2", "replica", False)]
            for nm, role, hot in items:
                cw = 170
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                svg.text(cx + 9, cy + 17.5, nm, "mk" if hot else "mi")
                svg.text(cx + cw - 9, cy + 17.5, role, "kk" if hot else "sb", "end")
                if hot:
                    trace_x.append(cx + cw / 2)
                cx += cw + 10
            svg.text(cx + 4, cy + 18, "log shipped in order")
        elif i == 6:
            items = [("write-ahead log", 150, False), ("Parquet blocks", 140, True), ("local disk · S3", 140, False),
                     ("SQL (DuckDB)", 130, False)]
            for k, (nm, cw, hot) in enumerate(items):
                svg.rect(cx, cy, cw, 26, "ch" if hot else "cp", 3)
                svg.text(cx + 9, cy + 17.5, nm, "kk" if hot else "rl")
                if hot:
                    trace_x.append(cx + cw / 2)
                if k < len(items) - 1:
                    svg.arrow(f"M {f(cx + cw)} {f(cy + 13)} H {f(cx + cw + 24 - 6)}", (cx + cw + 24, cy + 13, "right"),
                              "line")
                cx += cw + 24
    # one row's path: a hot line through the marked chip of each band. It runs
    # under the chips, so it shows only between them. The organization ->
    # identity -> session part always shows; from the session down, the row's
    # own path draws itself, holds, fades, and starts again.
    pts = []
    for i, xx in enumerate(trace_x):
        y = i * (bh + gap) + 16
        pts.append((xx, y, y + 26))

    def trace(a, b):
        x, top, _ = pts[a]
        d, length = [f"M {f(x)} {f(top + 13)}"], 0.0
        for k in range(a, b):
            x0, _, b0 = pts[k]
            x1, t1, b1 = pts[k + 1]
            mid = (b0 + t1) / 2
            d.append(f"V {f(mid)} H {f(x1)} V {f(t1 + 13)}")
            length += abs(mid - (pts[k][1] + 13)) + abs(x1 - x0) + abs(t1 + 13 - mid)
        return " ".join(d), length

    fixed, _ = trace(0, 2)
    row, L = trace(2, len(pts) - 1)
    P = svg.period
    a, b, c, e = 0.4 / P, 4.4 / P, 6.8 / P, 7.4 / P
    lay = [f'<path d="{fixed}" class="ht"/>', f'<g class="still"><path d="{row}" class="ht"/></g>',
           f'<g class="flow"><path d="{row}" class="ht" stroke-dasharray="{f(L + 2)} {f(L + 2)}" stroke-dashoffset="0">'
           f'<animate attributeName="stroke-dashoffset" dur="{f(P)}s" repeatCount="indefinite" '
           f'values="{f(L + 2)};{f(L + 2)};0;0" keyTimes="0;{a:.4f};{b:.4f};1"/>'
           f'<animate attributeName="opacity" dur="{f(P)}s" repeatCount="indefinite" '
           f'values="1;1;0;0" keyTimes="0;{c:.4f};{e:.4f};1"/></path></g>']
    svg.parts = back + lay + svg.parts
    # a dot at the head of the line while it draws
    svg.routes["row"] = row
    svg.flow.append(
        f'<circle r="5" class="dw" opacity="0"><animateMotion dur="{f(P)}s" repeatCount="indefinite" '
        f'keyPoints="0;0;1;1" keyTimes="0;{a:.4f};{b:.4f};1" calcMode="linear"><mpath xlink:href="#w-row"/>'
        f'</animateMotion><animate attributeName="opacity" dur="{f(P)}s" repeatCount="indefinite" '
        f'values="0;0;1;1;0;0" keyTimes="0;{a:.4f};{a + 0.01:.4f};{b:.4f};{b + 0.03:.4f};1"/></circle>')
    y = n * (bh + gap) + 20
    svg.spans(0, y, [("One row's path, marked: session ", "sb"), ("reviewer", "mi"), (" of ", "sb"),
                     ("triage-agent", "mi"), (" appends to ", "sb"), ("support", "mi"),
                     ("; the primary gives it position 214; it seals into Parquet.", "sb")])
    H = y + 20 + 40
    return render(th, svg, 1040, H, "statefs: the layers, from organization to disk", C_DESC)


# ---------------------------------------------------------------------------
# Option D: the zoom. An organization of many namespaces; one namespace's
# rows; what holds that namespace.

D_DESC = ("Three zoom levels. First, an organization holds many namespaces, grouped as the console groups them: "
          "shared channels, private session records (one per agent session), and data. Second, one channel, "
          "support, is an ordered log of rows; each row carries its position and its writer, _by, stamped by the "
          "member; readers hold a live tail and wake when a row lands. Third, one member group holds the "
          "namespace: the primary orders the appends and ships them to two replicas; rows go to a write-ahead "
          "log, then Parquet blocks on local disk and S3, which SQL reads.")


def option_d(th):
    sz = (17, 14, 13)
    svg = Svg(sz, period=9.0)
    pw = [300, 316, 300]
    gap = 42
    xs = [0, pw[0] + gap, pw[0] + gap + pw[1] + gap]
    top, ph = 44, 400
    heads = [("1", "an organization"), ("2", "one namespace"), ("3", "what holds it")]
    for (n, h), x, w in zip(heads, xs, pw):
        svg.spans(x, 22, [(n + "  ", "mn"), (h, "tt")])
    # panel 1: the organization's namespaces
    x, w = xs[0], pw[0]
    svg.rect(x, top, w, ph, "og", 8)
    svg.spans(x + 14, top + 26, [("acme", "mi"), ("  a tenant", "sb")])
    groups = [
        ("Shared", "channels", [("incidents", False), ("releases", False), ("support", True)]),
        ("Private", "session records", [("#6f1c2a4e", False), ("#9b3d4c2e", False), ("#3e7a91c0", False),
                                         ("#c41d08aa", False), ("#77b2e5f3", False), ("#0a5f62d1", False)]),
        ("Data", "anything else", [("orders", False), ("metrics", False)]),
    ]
    y = top + 50
    hot_box = None
    for g, sub, items in groups:
        svg.spans(x + 14, y + 4, [(g, "rl"), ("  " + sub, "sb")])
        y += 14
        cw, ch, cg = (w - 28 - 2 * 8) / 3, 26, 8
        for k, (nm, hot) in enumerate(items):
            r, c = divmod(k, 3)
            cx, cy = x + 14 + c * (cw + cg), y + r * (ch + 8)
            svg.rect(cx, cy, cw, ch, "ch" if hot else "cp", 3)
            svg.text(cx + 8, cy + 17.5, nm, "mk" if hot else "mi")
            if hot:
                hot_box = (cx, cy, cw, ch)
        rows_n = (len(items) + 2) // 3
        y += rows_n * (ch + 8) + 22
    svg.text(x + 14, top + ph - 60, "one session record per agent", "sb")
    svg.text(x + 14, top + ph - 40, "session, one writer each, named", "sb")
    svg.text(x + 14, top + ph - 20, "<identity>/…/<project>#<session>", "mn")
    # panel 2: the channel's rows
    x, w = xs[1], pw[1]
    svg.rect(x, top, w, ph, "bs")
    svg.spans(x + 14, top + 26, [("support", "mi"), ("  channel", "sb")])
    svg.text(x + 14, top + 56, "rows, oldest first", "rl")
    rows = [("211", "refund-svc", "report"), ("212", "dana", "comment"), ("213", "triage-agent", "question"),
            ("214", "dana", "answer")]
    svg.text(x + 24, top + 82, "pos", "mn")
    svg.text(x + 70, top + 82, "_by", "mn")
    svg.text(x + w - 24, top + 82, "kind", "mn", "end")
    for k, (pos, by, kind) in enumerate(rows):
        ry = top + 94 + k * 34
        newest = k == len(rows) - 1
        if newest:
            svg.rect(x + 14, ry, w - 28, 28, "nw", 3)
        c1, c2 = ("mk", "mk") if newest else ("mn", "mi")
        svg.text(x + 24, ry + 19, pos, c1)
        svg.text(x + 70, ry + 19, by, c2)
        svg.text(x + w - 24, ry + 19, kind, c1, "end")
    y = top + 94 + 4 * 34 + 26
    for line in ("one order for every writer", "_by: the writer, stamped by", "the member from the ticket",
                 "", "readers hold a live tail", "and wake when a row lands"):
        if line:
            svg.text(x + 14, y, line, "mn" if line.startswith("_by") else "sb")
        y += 22
    # panel 3: the group and storage
    x, w = xs[2], pw[2]
    svg.rect(x, top, w, ph, "bx")
    svg.spans(x + 14, top + 26, [("member group ", "rl"), ("group-a", "mi")])
    gy = top + 42
    svg.rect(x + 14, gy, w - 28, 30, "ch", 3)
    svg.text(x + 24, gy + 20, "group-a-0", "mk")
    svg.text(x + w - 24, gy + 20, "primary", "kk", "end")
    rw = (w - 28 - 10) / 2
    for k in range(2):
        rx = x + 14 + k * (rw + 10)
        svg.rect(rx, gy + 54, rw, 30, "cp", 3)
        svg.text(rx + 10, gy + 74, f"group-a-{k + 1}", "mi")
        svg.arrow(f"M {f(rx + rw / 2)} {f(gy + 30)} V {f(gy + 54 - 6)}", (rx + rw / 2, gy + 54, "down"), "hot")
    svg.text(x + 14, gy + 106, "the primary orders appends;", "sb")
    svg.text(x + 14, gy + 126, "replicas follow, in order", "sb")
    sy = gy + 146
    store = []
    for k, (t, s) in enumerate([("write-ahead log", "fsync on a sync append"), ("Parquet blocks", "local disk · S3"),
                                ("SQL", "DuckDB over blocks + tail")]):
        by_ = sy + k * 62
        store.append((x + 14, by_, w - 28, 46))
        svg.rect(x + 14, by_, w - 28, 46, "bx", 3)
        svg.text(x + 24, by_ + 20, t, "rl")
        svg.text(x + 24, by_ + 38, s, "sb")
        if k < 2:
            svg.arrow(f"M {f(x + w / 2)} {f(by_ + 46)} V {f(by_ + 62 - 6)}", (x + w / 2, by_ + 62, "down"),
                      "hot" if k == 0 else "line")
    # zoom wedges
    hx, hy, hw, hh = hot_box
    svg.path(f"M {f(hx + hw)} {f(hy)} L {f(xs[1])} {f(top)}", "dl")
    svg.path(f"M {f(hx + hw)} {f(hy + hh)} L {f(xs[1])} {f(top + ph)}", "dl")
    svg.path(f"M {f(xs[1] + pw[1])} {f(top)} L {f(xs[2])} {f(top)}", "dl")
    svg.path(f"M {f(xs[1] + pw[1])} {f(top + ph)} L {f(xs[2])} {f(top + ph)}", "dl")
    # animation: zoom from the channel to its newest row, from the row to the
    # group's primary, down to the replicas, then through storage to SQL
    row_y = top + 94 + 3 * 34 + 14
    z1 = (hx + hw, hy + hh / 2, xs[1] + 14, row_y)
    z2 = (xs[1] + pw[1] - 14, row_y, xs[2] + 14, gy + 15)
    svg.pulse(hx, hy, hw, hh, 0.2, 1.4, 3)
    svg.dot("z1", f"M {f(z1[0])} {f(z1[1])} L {f(z1[2])} {f(z1[3])}", 0.5, 1.6)
    svg.pulse(xs[1], top, pw[1], ph, 1.4, 2.8)
    svg.dot("z2", f"M {f(z2[0])} {f(z2[1])} L {f(z2[2])} {f(z2[3])}", 2.4, 3.5)
    svg.pulse(x + 14, gy, w - 28, 30, 3.3, 4.5, 3)
    for k in range(2):
        rx = x + 14 + k * (rw + 10) + rw / 2
        svg.dot(f"rep{k}", f"M {f(rx)} {f(gy + 30)} V {f(gy + 54)}", 3.9, 4.5)
    for k, box in enumerate(store):
        svg.pulse(*box, 4.6 + k * 1.15, 5.95 + k * 1.15, 3)
    svg.still_dot((z1[0] + z1[2]) / 2, (z1[1] + z1[3]) / 2)
    svg.still_dot((z2[0] + z2[2]) / 2, (z2[1] + z2[3]) / 2)
    y = top + ph + 34
    svg.text(0, y, "The directory places each namespace in a group and signs tickets; it carries no data.", "sb")
    H = y + 20 + 40
    return render(th, svg, 1040, H, "statefs: from an organization to one namespace to its storage", D_DESC)


OPTIONS = {"a": option_a, "b": option_b, "c": option_c, "d": option_d}
TALL = {"a": option_a_tall}

for key, fn in OPTIONS.items():
    for name, th in THEMES.items():
        p = f"{OUT}/layers-{key}-{name}.svg"
        open(p, "w").write(fn(th))
        print(p)
for key, fn in TALL.items():
    for name, th in THEMES.items():
        p = f"{OUT}/layers-{key}-tall-{name}.svg"
        open(p, "w").write(fn(th))
        print(p)
