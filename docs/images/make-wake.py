"""make-wake.py: writes the README's "wake each other" figure, four SVG files.

    python3 docs/images/make-wake.py docs/images

wake-light.svg and wake-dark.svg are the wide drawing; wake-tall-light.svg
and wake-tall-dark.svg are the same drawing for narrow screens. The README
picks one with <picture> media queries (color scheme, width), as it does
for the hero (make-hero.py), and the colours, type and marks are the hero's.

The figure shows an agent, a service and a person on one namespace. Each
one appends to it and holds a live tail on it (GET /api/v1/state/{ns}/events,
server-sent events). One loop of the animation: the agent appends, the row
goes down the other two tails and they wake; then the person appends, and
the agent and the service wake. SVG, CSS and SMIL only, no script, so it
animates inside an <img> on GitHub. With prefers-reduced-motion the moving
dots are hidden and a still frame shows.
"""
import sys

OUT = sys.argv[1] if len(sys.argv) > 1 else "."

THEMES = {
    "light": dict(ground="#fbfbf8", card="#d9d9d2", ink="#161614", muted="#5b5b55", line="#cfcfc7",
                  accent="#e1f038", hot="#b8c800", rim="#161614"),
    "dark": dict(ground="#161614", card="#2e2e2a", ink="#f1f1ec", muted="#b5b5ac", line="#3d3d38",
                 accent="#e1f038", hot="#e1f038", rim="#f1f1ec"),
}

SANS = "ui-sans-serif,-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif"
MONO = "ui-monospace,SFMono-Regular,Menlo,Consolas,monospace"

KIND = {"write": ("d-w", 5), "wake": ("d-r", 4.5)}

PERIOD = 8.0
# (route, start, end, kind): one loop. The agent appends; the service and
# the person wake. The person appends; the agent and the service wake.
TIMELINE = [
    ("appendA", 0.4, 1.4, "write"),
    ("tailS", 1.7, 2.7, "wake"),
    ("tailP", 1.75, 2.75, "wake"),
    ("appendP", 4.2, 5.2, "write"),
    ("tailA", 5.5, 6.5, "wake"),
    ("tailS", 5.55, 6.55, "wake"),
]

ACTORS = [
    ("agent", "an LLM session or a bot", "waits with parley wait"),
    ("service", "a worker or a pipeline", "follows with client.Events"),
    ("person", "at a terminal", "waits with parley wait"),
]
ACTORS_TALL = [
    ("agent", "LLM session", "parley wait"),
    ("service", "worker", "client.Events"),
    ("person", "at a terminal", "parley wait"),
]

ROWS = [("211", "refund-svc", "report"), ("212", "dana", "comment"), ("213", "triage-agent", "question")]

STEPS = [
    ("1", ["The agent appends a row."]),
    ("2", ["The member sends the row", "down each open live tail."]),
    ("3", ["The service and the person", "wake and act on it."]),
    ("4", ["Any of them appends next,", "and the others wake."]),
]

LABEL = ("How agents, services and people wake each other through one statefs namespace. Each of them "
         "appends rows to the namespace and holds a live tail on it, a server-sent event stream from the "
         "member. When the agent appends a row, the member sends that row down the open tails, so the "
         "service and the person wake and read it. When the person then appends, the agent and the "
         "service wake. Every writer gets the same order, and each reader keeps its own position.")


def f(v):
    s = f"{v:.4f}".rstrip("0").rstrip(".")
    return s if s else "0"


class Svg:
    def __init__(self, sizes):
        self.parts = []
        self.sz = sizes  # title, sub, mono

    def add(self, s):
        self.parts.append(s)

    def box(self, x, y, w, h, title, sub=(), strong=False, mono_sub=()):
        _, s, _ = self.sz
        self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="4" class="{"bs" if strong else "bx"}"/>')
        self.add(f'<text x="{x + 14}" y="{y + 28}" class="tt">{title}</text>')
        for i, line in enumerate(sub):
            cls = "mn" if i in mono_sub else "sb"
            self.add(f'<text x="{x + 14}" y="{y + 50 + i * (s + 6)}" class="{cls}">{line}</text>')

    def arrow(self, d, end, kind="line"):
        x, y, dr = end
        tri = {
            "right": f"{f(x)},{f(y)} {f(x - 7)},{f(y - 4)} {f(x - 7)},{f(y + 4)}",
            "left": f"{f(x)},{f(y)} {f(x + 7)},{f(y - 4)} {f(x + 7)},{f(y + 4)}",
            "down": f"{f(x)},{f(y)} {f(x - 4)},{f(y - 7)} {f(x + 4)},{f(y - 7)}",
            "up": f"{f(x)},{f(y)} {f(x - 4)},{f(y + 7)} {f(x + 4)},{f(y + 7)}",
        }[dr]
        cls = {"hot": "ht", "dashed": "dl", "line": "ln"}[kind]
        self.add(f'<path d="{d}" class="{cls}"/>')
        self.add(f'<polygon points="{tri}" class="{"ah" if kind == "hot" else "ar"}"/>')

    def text(self, x, y, s, cls="sb", anchor=None):
        a = f' text-anchor="{anchor}"' if anchor else ""
        self.add(f'<text x="{x}" y="{y}" class="{cls}"{a}>{s}</text>')


def style(th, sz):
    t, s, m = sz
    return f"""<style>
.bg{{fill:{th['ground']};stroke:{th['card']};stroke-width:1}}
.bx{{fill:{th['ground']};stroke:{th['line']};stroke-width:1}}
.bs{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.25}}
.nw{{fill:{th['accent']}}}
text{{font-family:{SANS}}}
.tt{{fill:{th['ink']};font-size:{t}px;font-weight:700}}
.sb{{fill:{th['muted']};font-size:{s}px}}
.rl{{fill:{th['ink']};font-size:{s}px;font-weight:700}}
.mn{{fill:{th['muted']};font-size:{m}px;font-family:{MONO}}}
.mi{{fill:{th['ink']};font-size:{m}px;font-family:{MONO}}}
.mk{{fill:#161614;font-size:{m}px;font-family:{MONO}}}
.ln{{stroke:{th['muted']};stroke-width:1;fill:none}}
.dl{{stroke:{th['muted']};stroke-width:1;fill:none;stroke-dasharray:4 4}}
.ht{{stroke:{th['hot']};stroke-width:2.5;fill:none}}
.ar{{fill:{th['muted']}}}
.ah{{fill:{th['hot']}}}
.d-w{{fill:{th['accent']};stroke:{th['rim']};stroke-width:{'1' if th is THEMES['light'] else '0'}}}
.d-r{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.5}}
.still{{display:none}}
@media (prefers-reduced-motion:reduce){{.flow{{display:none}}.still{{display:inline}}}}
</style>"""


def flow_svg():
    out = []
    for r, t0, t1, kind in TIMELINE:
        cls, rad = KIND[kind]
        a, b = t0 / PERIOD, t1 / PERIOD
        fade = 0.12 / PERIOD
        out.append(
            f'<circle r="{rad}" class="{cls}" opacity="0">'
            f'<animateMotion dur="{f(PERIOD)}s" repeatCount="indefinite" '
            f'calcMode="spline" keyPoints="0;0;1;1" keyTimes="0;{f(a)};{f(b)};1" '
            f'keySplines="0 0 1 1;.45 0 .35 1;0 0 1 1"><mpath xlink:href="#w-{r}"/></animateMotion>'
            f'<animate attributeName="opacity" dur="{f(PERIOD)}s" repeatCount="indefinite" '
            f'values="0;0;1;1;0;0" keyTimes="0;{f(a)};{f(a + fade)};{f(b - fade)};{f(b)};1"/>'
            f"</circle>"
        )
    return "".join(out)


def still_svg(still):
    out = []
    for x, y, kind in still:
        cls, rad = KIND[kind]
        out.append(f'<circle cx="{f(x)}" cy="{f(y)}" r="{rad}" class="{cls}"/>')
    return '<g class="still">' + "".join(out) + "</g>"


def legend(svg, x, y, step=24):
    rows = [("write", "append"), ("wake", "a row down a live tail: wake")]
    for i, (kind, label) in enumerate(rows):
        cls, rad = KIND[kind]
        yy = y + i * step
        svg.add(f'<circle cx="{x + 6}" cy="{yy - 4}" r="{rad}" class="{cls}"/>')
        svg.text(x + 22, yy, label)


def log_rows(svg, x, y, w, pos_w, step):
    """The namespace's newest rows, oldest first; the newest is marked."""
    for i, (pos, who, kind) in enumerate(ROWS):
        yy = y + i * step
        newest = i == len(ROWS) - 1
        if newest:
            svg.add(f'<rect x="{x}" y="{yy - 19}" width="{w}" height="{step - 4}" rx="3" class="nw"/>')
        pc, wc = ("mk", "mk") if newest else ("mn", "mi")
        svg.add(f'<text x="{x + 10}" y="{yy}" class="{pc}">{pos}</text>')
        svg.add(f'<text x="{x + 10 + pos_w}" y="{yy}" class="{wc}">{who}</text>')
        svg.add(f'<text x="{x + w - 10}" y="{yy}" class="{pc}" text-anchor="end">{kind}</text>')


def wide(th):
    sz = (17, 14, 13)
    svg = Svg(sz)
    ax, aw, ah = 0, 240, 104
    nx, nw = 500, 260
    tops = [40, 190, 340]
    routes = {}
    keys = "ASP"
    for i, (title, l1, l2) in enumerate(ACTORS):
        y = tops[i]
        svg.box(ax, y, aw, ah, title, [l1, l2], strong=(i == 0))
        ya, yt = y + 36, y + 72
        svg.arrow(f"M {ax + aw} {ya} H {nx - 8}", (nx, ya, "right"), "hot")
        svg.arrow(f"M {nx} {yt} H {ax + aw + 8}", (ax + aw, yt, "left"), "dashed")
        svg.text(ax + aw + 14, ya - 8, "append")
        svg.text(ax + aw + 14, yt - 8, "live tail (SSE)")
        routes["append" + keys[i]] = f"M {ax + aw} {ya} H {nx}"
        routes["tail" + keys[i]] = f"M {nx} {yt} H {ax + aw}"

    svg.box(nx, 16, nw, 452, "namespace", ["support"], strong=True, mono_sub=(0,))
    svg.text(nx + 14, 104, "held by its member group")
    svg.text(nx + 14, 138, "rows, oldest first", "rl")
    log_rows(svg, nx + 10, 174, nw - 20, 46, 34)
    svg.text(nx + 14, 300, "one order for every writer")
    svg.text(nx + 14, 324, "each reader keeps its position")
    svg.text(nx + 14, 372, "GET /api/v1/state/{ns}/events", "mn")
    svg.text(nx + 14, 394, "rows as they land · head when idle", "sb")
    svg.text(nx + 14, 416, "ends when the ticket expires;", "sb")
    svg.text(nx + 14, 438, "the reader resumes from its position", "sb")

    sx = 800
    svg.text(sx, 40, "what happens", "tt")
    y = 78
    for n, lines in STEPS:
        svg.text(sx, y, n, "rl")
        for j, line in enumerate(lines):
            svg.text(sx + 20, y + j * 20, line)
        y += 20 * len(lines) + 18
    legend(svg, sx, 300, 26)

    still = [(370, tops[0] + 36, "write"), (370, tops[1] + 72, "wake"), (370, tops[2] + 72, "wake")]
    return render(th, sz, "-20 -20 1040 508", 1040, 508, svg, routes, still)


def tall(th):
    sz = (16, 13, 11.5)
    svg = Svg(sz)
    bw, gap, bh = 114, 9, 92
    ny = 190
    routes = {}
    keys = "ASP"
    for i, (title, l1, l2) in enumerate(ACTORS_TALL):
        x = i * (bw + gap)
        svg.box(x, 0, bw, bh, title, [l1, l2], strong=(i == 0), mono_sub=(1,))
        cx = x + bw / 2
        xa, xt = cx - 18, cx + 18
        svg.arrow(f"M {f(xa)} {bh} V {ny - 8}", (xa, ny, "down"), "hot")
        svg.arrow(f"M {f(xt)} {ny} V {bh + 8}", (xt, bh, "up"), "dashed")
        routes["append" + keys[i]] = f"M {f(xa)} {bh} V {ny}"
        routes["tail" + keys[i]] = f"M {f(xt)} {ny} V {bh}"

    svg.box(0, ny, 360, 300, "namespace", ["support"], strong=True, mono_sub=(0,))
    svg.text(120, ny + 28, "held by its member group", "sb")
    log_rows(svg, 10, ny + 96, 340, 42, 32)
    svg.text(14, ny + 200, "one order for every writer")
    svg.text(14, ny + 222, "each reader keeps its position")
    svg.text(14, ny + 254, "GET /api/v1/state/{ns}/events", "mn")
    svg.text(14, ny + 276, "rows as they land · ends at ticket expiry")

    y = ny + 340
    svg.text(0, y, "what happens", "tt")
    y += 34
    for n, lines in STEPS:
        svg.text(0, y, n, "rl")
        for j, line in enumerate(lines):
            svg.text(20, y + j * 19, line)
        y += 19 * len(lines) + 12
    # The lines have no labels here (no room between them), so the legend
    # names each line with the dot that moves on it.
    ly = y + 14
    for i, (cls, kind, label) in enumerate((("ht", "write", "append"), ("dl", "wake", "live tail (SSE): a row wakes the reader"))):
        yy = ly + i * 26
        dc, rad = KIND[kind]
        svg.add(f'<path d="M 0 {yy - 4} H 28" class="{cls}"/>')
        svg.add(f'<circle cx="14" cy="{yy - 4}" r="{rad}" class="{dc}"/>')
        svg.text(40, yy, label)
    h = ly + 26 + 30

    still = [(39, 140, "write"), (180 + 18, 150, "wake"), (303 + 18, 150, "wake")]
    return render(th, sz, f"-16 -16 392 {h}", 392, h, svg, routes, still)


def render(th, sz, vb, w, h, svg, routes, still):
    x0, y0 = (float(v) for v in vb.split()[:2])
    head = (f'<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" '
            f'viewBox="{vb}" width="{w}" height="{h}" role="img" aria-labelledby="t d">'
            f'<title id="t">statefs: agents, services and people wake each other</title>'
            f'<desc id="d">{LABEL}</desc>')
    bg = f'<rect x="{x0 + 0.5}" y="{y0 + 0.5}" width="{w - 1}" height="{h - 1}" rx="12" class="bg"/>'
    defs = "<defs>" + "".join(f'<path id="w-{k}" d="{v}"/>' for k, v in routes.items()) + "</defs>"
    body = "\n".join(svg.parts)
    return (head + style(th, sz) + defs + bg + "\n" + body + "\n" + still_svg(still)
            + '<g class="flow">' + flow_svg() + "</g></svg>\n")


for name, th in THEMES.items():
    for layout, fn in (("", wide), ("-tall", tall)):
        p = f"{OUT}/wake{layout}-{name}.svg"
        s = fn(th)
        open(p, "w").write(s)
        print(p, len(s.encode()))
