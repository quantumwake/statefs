"""make-hero.py: writes the README's animated hero, four SVG files.

    python3 docs/images/make-hero.py docs/images

hero-light.svg and hero-dark.svg are the wide drawing; hero-tall-light.svg
and hero-tall-dark.svg are the same drawing for narrow screens. The README
picks one with <picture> media queries (color scheme, width).

The files are SVG, CSS and SMIL only, with no script, so they animate inside
an <img> on GitHub. Each dot loops on its own period with a negative start
offset, so the drawing starts busy and the dots do not move in step. With
prefers-reduced-motion, the moving dots are hidden and a still frame shows.
The random seeds are fixed, so a re-run writes the same files.
"""
import math
import random
import re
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

KIND = {  # dot class, radius
    "write": ("d-w", 5),
    "hop": ("d-w", 4),
    "read": ("d-r", 4.5),
    "auth": ("d-a", 3.5),
    "block": ("d-b", 6),
}


def plen(d):
    """Length of an M/H/V path."""
    toks = re.findall(r"[MHV]|-?\d+(?:\.\d+)?", d)
    x = y = 0.0
    total = 0.0
    i = 0
    while i < len(toks):
        c = toks[i]
        if c == "M":
            x, y = float(toks[i + 1]), float(toks[i + 2])
            i += 3
        elif c == "H":
            nx = float(toks[i + 1])
            total += abs(nx - x)
            x = nx
            i += 2
        elif c == "V":
            ny = float(toks[i + 1])
            total += abs(ny - y)
            y = ny
            i += 2
        else:
            raise ValueError(c)
    return total


def f(v):
    s = f"{v:.4f}".rstrip("0").rstrip(".")
    return s if s else "0"


class Svg:
    def __init__(self, sizes):
        self.parts = []
        self.sz = sizes  # title, sub, mono

    def add(self, s):
        self.parts.append(s)

    def box(self, x, y, w, h, title, sub=(), strong=False):
        t, s, _ = self.sz
        self.add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="4" class="{"bs" if strong else "bx"}"/>')
        self.add(f'<text x="{x + 14}" y="{y + 28}" class="tt">{title}</text>')
        for i, line in enumerate(sub):
            self.add(f'<text x="{x + 14}" y="{y + 50 + i * (s + 6)}" class="sb">{line}</text>')

    def arrow(self, d, end, kind="line"):
        x, y, dr = end
        x, y = float(x), float(y)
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


def geom(x, y, mw, gap):
    top = y + 38
    bottom = top + 48
    centers = [x + 14 + j * (mw + gap) + mw / 2 for j in range(3)]
    return dict(top=top, bottom=bottom, mid=top + 24, centers=centers, bracket=bottom + 14)


def ship_routes(g, primary):
    p = g["centers"][primary]
    return [f"M {f(p)} {g['bottom']} V {g['bracket']} H {f(c)} V {g['bottom']}"
            for j, c in enumerate(g["centers"]) if j != primary]


def group(svg, x, y, w, mw, gap, gid, primary, namespaces, show_ship, compact):
    g = geom(x, y, mw, gap)
    _, s, m = svg.sz
    svg.add(f'<rect x="{x}" y="{y}" width="{w}" height="150" rx="4" class="gp"/>')
    svg.add(f'<text x="{x + 14}" y="{y + 24}"><tspan class="sb">member group </tspan><tspan class="mn">{gid}</tspan></text>')
    for j, c in enumerate(g["centers"]):
        left = c - mw / 2
        is_p = j == primary
        svg.add(f'<rect x="{f(left)}" y="{g["top"]}" width="{mw}" height="48" rx="4" class="{"bs" if is_p else "bx"}"/>')
        svg.add(f'<text x="{f(left + 10)}" y="{g["top"] + 19}" class="mn">{gid}-{j}</text>')
        svg.add(f'<text x="{f(left + 10)}" y="{g["top"] + 38}" class="{"rl" if is_p else "sb"}">{"primary" if is_p else "replica"}</text>')
    pc = g["centers"][primary]
    lo, hi = min(g["centers"]), max(g["centers"])
    svg.add(f'<path d="M {f(pc)} {g["bottom"]} V {g["bracket"]} M {f(lo)} {g["bracket"]} H {f(hi)}" class="ln"/>')
    for j, c in enumerate(g["centers"]):
        if j == primary:
            continue
        svg.arrow(f"M {f(c)} {g['bracket']} V {g['bottom'] + 7}", (f(c), g["bottom"], "up"))
    if show_ship:
        svg.text(x + 14, y + 120, "shipped in order")
    pre = "" if compact else '<tspan class="sb">namespaces </tspan>'
    svg.add(f'<text x="{x + 14}" y="{y + 140}">{pre}<tspan class="mi">{namespaces}</tspan></text>')
    return g


# ── the flow ────────────────────────────────────────────────────────────────

def chains(n_write_a=5, n_write_b=4, n_read=3, n_auth=2):
    """The entries that loop: writes to each group (some seal a block to S3), reads, sign-ins."""
    out = []
    for i in range(n_write_a):
        out.append(("write", "A", i in (0, 3)))
    for i in range(n_write_b):
        out.append(("write", "B", i in (1, 3)))
    for _ in range(n_read):
        out.append(("read", None, False))
    for _ in range(n_auth):
        out.append(("auth", None, False))
    return out


def build_flow(routes, rng, speed=330.0):
    specs = []
    plan = chains()
    for kind, g, block in plan:
        sp = speed * rng.uniform(0.8, 1.2)
        dur = lambda r: max(0.25, plen(routes[r]) / sp)
        legs = []  # (route, t0, t1, back, kind)
        t = 0.04
        if kind == "write":
            d = dur("append" + g)
            legs.append(("append" + g, t, t + d, False, "write"))
            t1 = t + d + rng.uniform(0.04, 0.1)
            for k in (0, 1):
                s0 = t1 + rng.uniform(0, 0.12)
                legs.append((f"ship{g}{k}", s0, s0 + dur(f"ship{g}{k}"), False, "hop"))
            e0 = t1 + rng.uniform(0.08, 0.22)
            e1 = e0 + dur("eng" + g)
            legs.append(("eng" + g, e0, e1, False, "hop"))
            k0 = e1 + rng.uniform(0.06, 0.2)
            k1 = k0 + dur("disk")
            legs.append(("disk", k0, k1, False, "hop"))
            if block:
                b0 = k1 + rng.uniform(0.15, 0.5)
                legs.append(("s3", b0, b0 + dur("s3") * 1.3, False, "block"))
        elif kind == "read":
            seq = [("sql", False), ("readUp", False), ("readUp", True), ("sql", True)]
            for r, back in seq:
                d = dur(r)
                legs.append((r, t, t + d, back, "read"))
                t = t + d + rng.uniform(0.06, 0.22)
        else:
            d = dur("signIn")
            legs.append(("signIn", t, t + d, False, "auth"))
            t2 = t + d + rng.uniform(0.15, 0.35)
            legs.append(("signIn", t2, t2 + d, True, "auth"))
        end = max(l[2] for l in legs)
        idle = {"write": (0.3, 2.2), "read": (0.8, 3.0), "auth": (2.0, 4.5)}[kind]
        period = end + rng.uniform(*idle)
        begin = -rng.uniform(0, period)
        specs.append((legs, period, begin))
    return specs


def flow_svg(specs):
    out = []
    for legs, period, begin in specs:
        for r, t0, t1, back, kind in legs:
            cls, rad = KIND[kind]
            a, b = t0 / period, t1 / period
            fade = min(0.12, 0.2 * (t1 - t0)) / period
            kp = "1;1;0;0" if back else "0;0;1;1"
            out.append(
                f'<circle r="{rad}" class="{cls}" opacity="0">'
                f'<animateMotion dur="{f(period)}s" begin="{f(begin)}s" repeatCount="indefinite" '
                f'calcMode="spline" keyPoints="{kp}" keyTimes="0;{f(a)};{f(b)};1" '
                f'keySplines="0 0 1 1;.45 0 .35 1;0 0 1 1"><mpath xlink:href="#r-{r}"/></animateMotion>'
                f'<animate attributeName="opacity" dur="{f(period)}s" begin="{f(begin)}s" repeatCount="indefinite" '
                f'values="0;0;1;1;0;0" keyTimes="0;{f(a)};{f(a + fade)};{f(b - fade)};{f(b)};1"/>'
                f"</circle>"
            )
    return "".join(out)


def style(th, sz):
    t, s, m = sz
    return f"""<style>
.bg{{fill:{th['ground']};stroke:{th['card']};stroke-width:1}}
.bx{{fill:{th['ground']};stroke:{th['line']};stroke-width:1}}
.bs{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.25}}
.gp{{fill:none;stroke:{th['line']};stroke-width:1}}
text{{font-family:{SANS}}}
.tt{{fill:{th['ink']};font-size:{t}px;font-weight:700}}
.sb{{fill:{th['muted']};font-size:{s}px}}
.rl{{fill:{th['ink']};font-size:{s}px;font-weight:700}}
.mn{{fill:{th['muted']};font-size:{m}px;font-family:{MONO}}}
.mi{{fill:{th['ink']};font-size:{m}px;font-family:{MONO}}}
.ln{{stroke:{th['muted']};stroke-width:1;fill:none}}
.dl{{stroke:{th['muted']};stroke-width:1;fill:none;stroke-dasharray:4 4}}
.ht{{stroke:{th['hot']};stroke-width:2.5;fill:none}}
.ar{{fill:{th['muted']}}}
.ah{{fill:{th['hot']}}}
.d-w{{fill:{th['accent']};stroke:{th['rim']};stroke-width:{'1' if th is THEMES['light'] else '0'}}}
.d-r{{fill:{th['ground']};stroke:{th['ink']};stroke-width:1.5}}
.d-a{{fill:{th['ink']}}}
.d-b{{fill:{th['accent']};stroke:{th['rim']};stroke-width:1.5}}
.still{{display:none}}
@media (prefers-reduced-motion:reduce){{.flow{{display:none}}.still{{display:inline}}}}
</style>"""


def defs(routes):
    return "<defs>" + "".join(f'<path id="r-{k}" d="{v}"/>' for k, v in routes.items()) + "</defs>"


def still_svg(still):
    out = []
    for x, y, kind in still:
        cls, rad = KIND[kind]
        out.append(f'<circle cx="{f(x)}" cy="{f(y)}" r="{rad}" class="{cls}"/>')
    return '<g class="still">' + "".join(out) + "</g>"


def legend(svg, x, y, rows, step=24):
    for i, (kind, label) in enumerate(rows):
        cls, rad = KIND[kind]
        yy = y + i * step
        svg.add(f'<circle cx="{x + 6}" cy="{yy - 4}" r="{rad}" class="{cls}"/>')
        svg.text(x + 22, yy, label)


LABEL = ("How statefs moves data. An app signs in at the directory, which checks who it is, places each "
         "namespace in a member group and issues short-lived tickets; the directory carries no data. The app "
         "appends with a ticket straight to the primary member of group-a or group-b. Each primary ships the "
         "rows to its replicas in order. The engine in every member keeps a write-ahead log, Parquet blocks "
         "and indexes, compacts them, writes to local disk and tiers sealed Parquet to S3. The query service "
         "answers SQL through DuckDB by reading the same namespaces back.")

LEGEND = [("write", "append, ship, store"), ("read", "SQL read"), ("auth", "sign-in"), ("block", "Parquet block to S3")]


def wide(th):
    sz = (17, 14, 13)
    svg = Svg(sz)
    ga = geom(330, 170, 98, 14)
    gb = geom(330, 340, 98, 14)
    a0, a1 = ship_routes(ga, 0)
    b0, b1 = ship_routes(gb, 1)
    pb = gb["centers"][1]
    routes = {
        "signIn": "M 85 182 V 76 H 330",
        "appendA": f"M 170 {ga['mid']} H 344",
        "appendB": f"M 170 270 H 315 V 330 H {f(pb)} V {gb['top']}",
        "shipA0": a0, "shipA1": a1, "shipB0": b0, "shipB1": b1,
        "engA": "M 680 245 H 710 V 215 H 740",
        "engB": "M 680 415 H 710 V 215 H 740",
        "disk": "M 800 270 V 320",
        "s3": "M 940 270 V 320",
        "sql": "M 85 282 V 555 H 330",
        "readUp": "M 505 520 V 490",
    }
    svg.box(0, 182, 170, 100, "your app", ["person or agent", "SDK · CLI"], strong=True)
    svg.arrow("M 85 182 V 76 H 322", (330, 76, "right"))
    svg.text(100, 64, "1 · sign in")
    svg.text(100, 99, "API key · keypair · OIDC")
    svg.box(330, 16, 350, 120, "directory", ["who you are · organization · grants", "placement · term fencing", "short-lived tickets"])
    svg.text(666, 44, "carries no data", anchor="end")
    svg.arrow("M 505 136 V 162", (505, 170, "down"), "dashed")
    group(svg, 330, 170, 350, 98, 14, "group-a", 0, "orders · sessions", True, False)
    group(svg, 330, 340, 350, 98, 14, "group-b", 1, "market-ticks", True, False)
    svg.arrow(f"M 170 {ga['mid']} H 336", (344, ga["mid"], "right"), "hot")
    svg.arrow(f"M 170 270 H 315 V 330 H {f(pb)} V {gb['top'] - 8}", (f(pb), gb["top"], "down"), "hot")
    svg.text(184, 220, "2 · append")
    svg.text(184, 256, "with a ticket")
    svg.box(330, 520, 350, 70, "query service", ["SQL on DuckDB, under your tickets"])
    svg.arrow("M 85 282 V 555 H 322", (330, 555, "right"))
    svg.text(184, 545, "3 · SQL")
    svg.arrow("M 505 520 V 497", (505, 490, "up"), "dashed")
    svg.arrow("M 680 245 H 710 M 680 415 H 710 V 215 H 732", (740, 215, "right"))
    svg.box(740, 170, 260, 100, "engine, in every member", ["WAL · Parquet · indexes", "compaction"], strong=True)
    svg.arrow("M 800 270 V 312", (800, 320, "down"))
    svg.arrow("M 940 270 V 312", (940, 320, "down"))
    svg.box(740, 320, 120, 70, "local disk", ["WAL · Parquet"])
    svg.box(880, 320, 120, 70, "S3", ["Parquet, tiered"])
    legend(svg, 744, 470, LEGEND, 26)
    still = [(262, ga["mid"], "write"), (449, ga["bracket"], "hop"), (pb, 352, "write"), (85, 430, "read"),
             (800, 296, "hop"), (85, 120, "auth"), (940, 300, "block")]
    rng = random.Random(11)
    specs = build_flow(routes, rng)
    return render(th, sz, "-20 -20 1040 640", 1040, 640, svg, routes, specs, still)


def tall(th):
    sz = (16, 13, 12)
    svg = Svg(sz)
    ga = geom(40, 302, 84, 12)
    gb = geom(40, 472, 84, 12)
    a0, a1 = ship_routes(ga, 0)
    b0, b1 = ship_routes(gb, 1)
    pb = gb["centers"][1]
    routes = {
        "signIn": "M 180 84 V 140",
        "appendA": f"M 90 42 H 16 V {ga['mid']} H 54",
        "appendB": f"M 90 42 H 16 V 462 H {f(pb + 28)} V {gb['top']}",
        "shipA0": a0, "shipA1": a1, "shipB0": b0, "shipB1": b1,
        "engA": f"M 344 {ga['mid']} H 352 V 840 H 344",
        "engB": f"M 344 {gb['mid']} H 352 V 840 H 344",
        "disk": "M 112 890 V 930",
        "s3": "M 272 890 V 930",
        "sql": "M 90 42 H 16 V 715 H 40",
        "readUp": "M 192 680 V 622",
    }
    svg.box(90, 0, 180, 84, "your app", ["person or agent · SDK · CLI"], strong=True)
    svg.arrow("M 180 84 V 132", (180, 140, "down"))
    svg.text(192, 106, "1 · sign in")
    svg.text(192, 124, "API key · keypair · OIDC")
    svg.box(40, 140, 304, 124, "directory", ["who you are · organization · grants", "placement · term fencing", "short-lived tickets"])
    svg.text(330, 168, "carries no data", anchor="end")
    svg.arrow("M 290 264 V 294", (290, 302, "down"), "dashed")
    svg.arrow(f"M 90 42 H 16 V {ga['mid']} H 46", (54, ga["mid"], "right"), "hot")
    svg.arrow(f"M 16 462 H {f(pb + 28)} V {gb['top'] - 8}", (f(pb + 28), gb["top"], "down"), "hot")
    svg.text(26, 290, "2 · append, with a ticket")
    group(svg, 40, 302, 304, 84, 12, "group-a", 0, "orders · sessions", True, True)
    group(svg, 40, 472, 304, 84, 12, "group-b", 1, "market-ticks", True, True)
    svg.arrow(f"M 16 {ga['mid']} V 715 H 32", (40, 715, "right"))
    svg.text(26, 662, "3 · SQL")
    svg.box(40, 680, 304, 70, "query service", ["SQL on DuckDB, under your tickets"])
    svg.arrow("M 192 680 V 629", (192, 622, "up"), "dashed")
    svg.arrow("M 344 364 H 352 V 840 M 344 534 H 352", (344, 840, "left"))
    svg.box(40, 790, 304, 100, "engine, in every member", ["WAL · Parquet · indexes", "compaction"], strong=True)
    svg.arrow("M 112 890 V 922", (112, 930, "down"))
    svg.arrow("M 272 890 V 922", (272, 930, "down"))
    svg.box(40, 930, 144, 70, "local disk", ["WAL · Parquet"])
    svg.box(200, 930, 144, 70, "S3", ["Parquet, tiered"])
    legend(svg, 44, 1030, LEGEND[:2], 22)
    legend(svg, 204, 1030, LEGEND[2:], 22)
    still = [(16, 230, "write"), (144, ga["bracket"], "hop"), (110, 462, "write"), (16, 640, "read"),
             (112, 912, "hop"), (180, 112, "auth")]
    rng = random.Random(23)
    specs = build_flow(routes, rng, speed=300.0)
    return render(th, sz, "-16 -16 392 1086", 392, 1086, svg, routes, specs, still)


def render(th, sz, vb, w, h, svg, routes, specs, still):
    x0, y0 = (float(v) for v in vb.split()[:2])
    head = (f'<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" '
            f'viewBox="{vb}" width="{w}" height="{h}" role="img" aria-labelledby="t d">'
            f'<title id="t">statefs: how a write and a read flow</title><desc id="d">{LABEL}</desc>')
    bg = f'<rect x="{x0 + 0.5}" y="{y0 + 0.5}" width="{w - 1}" height="{h - 1}" rx="12" class="bg"/>'
    body = "\n".join(svg.parts)
    return (head + style(th, sz) + defs(routes) + bg + "\n" + body + "\n" + still_svg(still)
            + '<g class="flow">' + flow_svg(specs) + "</g></svg>\n")


for name, th in THEMES.items():
    for layout, fn in (("", wide), ("-tall", tall)):
        p = f"{OUT}/hero{layout}-{name}.svg"
        s = fn(th)
        open(p, "w").write(s)
        print(p, len(s.encode()))
