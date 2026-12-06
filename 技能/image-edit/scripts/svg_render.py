#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""极简 SVG 光栅化器：把矢量图形画到图片上（只依赖 Pillow + 标准库）。

用途：给图片叠加"画线条"式的图层——红圈、方框、箭头、手绘涂鸦、标注线。
模型可以直接生成 SVG 文本（就像画图那样），交给本模块渲染成带透明通道的位图，
再合成到目标图片上。

支持：
  元素  svg / g / path / rect / circle / ellipse / line / polyline / polygon / text
  path 命令  M L H V C S Q T A Z（大小写均可，相对/绝对）
  属性  fill / stroke / stroke-width / opacity / fill-opacity / stroke-opacity /
        transform(translate|scale|rotate|matrix) / style="..." 内联样式
  坐标  viewBox 自动映射；长度可带 px，可带 %（相对画布宽/高）
不支持：渐变、滤镜、clipPath、mask、CSS 类选择器、动画、use/symbol。
"""

import math
import re
import xml.etree.ElementTree as ET

from PIL import Image, ImageDraw, ImageFont

__all__ = ["render_svg", "parse_color", "parse_path", "find_cjk_font"]

# ---------------------------------------------------------------- 颜色

_NAMED = {
    "black": (0, 0, 0), "white": (255, 255, 255), "red": (255, 0, 0),
    "green": (0, 128, 0), "blue": (0, 0, 255), "yellow": (255, 255, 0),
    "orange": (255, 165, 0), "purple": (128, 0, 128), "gray": (128, 128, 128),
    "grey": (128, 128, 128), "pink": (255, 192, 203), "brown": (165, 42, 42),
    "cyan": (0, 255, 255), "magenta": (255, 0, 255), "gold": (255, 215, 0),
    "silver": (192, 192, 192), "navy": (0, 0, 128), "teal": (0, 128, 128),
    "lime": (0, 255, 0), "skyblue": (135, 206, 235), "lightgreen": (144, 238, 144),
    "lightblue": (173, 216, 230), "lightgray": (211, 211, 211),
    "lightgrey": (211, 211, 211), "darkred": (139, 0, 0), "darkblue": (0, 0, 139),
    "darkgreen": (0, 100, 0), "tomato": (255, 99, 71), "crimson": (220, 20, 60),
    "dodgerblue": (30, 144, 255), "royalblue": (65, 105, 225),
    "goldenrod": (218, 165, 32), "salmon": (250, 128, 114),
    "indianred": (205, 92, 92), "wheat": (245, 222, 179), "beige": (245, 245, 220),
    # 中文颜色名（方便模型直接写"红色"）
    "红": (255, 0, 0), "红色": (255, 0, 0), "绿": (0, 128, 0), "绿色": (0, 128, 0),
    "蓝": (0, 0, 255), "蓝色": (0, 0, 255), "黄": (255, 255, 0), "黄色": (255, 255, 0),
    "黑": (0, 0, 0), "黑色": (0, 0, 0), "白": (255, 255, 255), "白色": (255, 255, 255),
    "橙": (255, 165, 0), "橙色": (255, 165, 0), "紫": (128, 0, 128), "紫色": (128, 0, 128),
    "灰": (128, 128, 128), "灰色": (128, 128, 128), "青": (0, 255, 255),
    "粉": (255, 192, 203), "粉色": (255, 192, 203),
}

_HEX_RE = re.compile(r"^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$")
_RGB_RE = re.compile(r"^rgba?\(([^)]*)\)$")


def parse_color(value, default=(0, 0, 0, 255)):
    """把颜色字符串解析成 RGBA 四元组；none/transparent 返回 None。"""
    if value is None:
        return default
    s = str(value).strip().lower()
    if s in ("none", "transparent") or s == "":
        return None
    if s.startswith("url("):          # 渐变等，退化为默认色
        return default
    if _HEX_RE.match(s):
        h = s[1:]
        if len(h) == 3:
            h = "".join(c * 2 for c in h)
        if len(h) == 8:
            return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16), int(h[6:8], 16))
        return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16), 255)
    m = _RGB_RE.match(s)
    if m:
        parts = [p.strip() for p in re.split(r"[,\s/]+", m.group(1)) if p.strip()]
        vals = []
        for p in parts[:4]:
            if p.endswith("%"):
                vals.append(round(float(p[:-1]) * 255 / 100))
            else:
                vals.append(float(p))
        r, g, b = (int(v) for v in vals[:3])
        a = int(vals[3] * 255) if len(vals) > 3 and vals[3] <= 1 else (
            int(vals[3]) if len(vals) > 3 else 255)
        return (max(0, min(255, r)), max(0, min(255, g)), max(0, min(255, b)),
                max(0, min(255, a)))
    if s in _NAMED:
        return _NAMED[s] + (255,)
    return default


# ---------------------------------------------------------------- 字体

_FONT_CANDIDATES = [
    r"C:\Windows\Fonts\msyh.ttc", r"C:\Windows\Fonts\msyh.ttf",
    r"C:\Windows\Fonts\msyhbd.ttc", r"C:\Windows\Fonts\simhei.ttf",
    r"C:\Windows\Fonts\simsun.ttc", r"C:\Windows\Fonts\simkai.ttf",
    r"C:\Windows\Fonts\Deng.ttf", r"C:\Windows\Fonts\arial.ttf",
    "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    "/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
    "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
    "/usr/share/fonts/noto-cjk/NotoSansCJK-Regular.ttc",
    "/System/Library/Fonts/PingFang.ttc",
    "/System/Library/Fonts/Supplemental/Songti.ttc",
    "/System/Library/Fonts/Helvetica.ttc",
]


def find_cjk_font(explicit=None):
    """找一个能显示中文的字体文件路径；explicit 优先。"""
    if explicit:
        try:
            ImageFont.truetype(str(explicit), 12)
            return str(explicit)
        except Exception:
            pass
    import glob
    import os
    cands = list(_FONT_CANDIDATES)
    for pat in ("/usr/share/fonts/**/*CJK*.ttc", "/usr/share/fonts/**/*CJK*.otf",
                "/usr/share/fonts/**/wqy*.tt*", r"C:\Windows\Fonts\msyh*.tt*"):
        cands.extend(sorted(glob.glob(pat, recursive=True)))
    for p in cands:
        if p and os.path.exists(p):
            try:
                ImageFont.truetype(p, 12)
                return p
            except Exception:
                continue
    return None


# ---------------------------------------------------------------- 矩阵

def mat_mul(m1, m2):
    a1, b1, c1, d1, e1, f1 = m1
    a2, b2, c2, d2, e2, f2 = m2
    return (a1 * a2 + c1 * b2, b1 * a2 + d1 * b2,
            a1 * c2 + c1 * d2, b1 * c2 + d1 * d2,
            a1 * e2 + c1 * f2 + e1, b1 * e2 + d1 * f2 + f1)


def mat_apply(m, x, y):
    a, b, c, d, e, f = m
    return (a * x + c * y + e, b * x + d * y + f)


def mat_scale(m):
    return math.sqrt(abs(m[0] * m[3] - m[1] * m[2])) or 1e-9


_TRANSFORM_RE = re.compile(r"(matrix|translate|scale|rotate|skewX|skewY)\s*\(([^)]*)\)")


def parse_transform(text):
    m = (1.0, 0.0, 0.0, 1.0, 0.0, 0.0)
    if not text:
        return m
    for name, args in _TRANSFORM_RE.findall(text):
        nums = [float(v) for v in re.split(r"[,\s]+", args.strip()) if v.strip()]
        if not nums:
            continue
        if name == "matrix" and len(nums) >= 6:
            t = tuple(nums[:6])
        elif name == "translate":
            t = (1, 0, 0, 1, nums[0], nums[1] if len(nums) > 1 else 0)
        elif name == "scale":
            sx = nums[0]
            sy = nums[1] if len(nums) > 1 else sx
            t = (sx, 0, 0, sy, 0, 0)
        elif name == "rotate":
            a = math.radians(nums[0])
            ca, sa = math.cos(a), math.sin(a)
            if len(nums) > 2:
                cx, cy = nums[1], nums[2]
                t = mat_mul(mat_mul((1, 0, 0, 1, cx, cy), (ca, sa, -sa, ca, 0, 0)),
                            (1, 0, 0, 1, -cx, -cy))
            else:
                t = (ca, sa, -sa, ca, 0, 0)
        elif name == "skewX":
            t = (1, 0, math.tan(math.radians(nums[0])), 1, 0, 0)
        else:  # skewY
            t = (1, math.tan(math.radians(nums[0])), 0, 1, 0, 0)
        m = mat_mul(m, t)
    return m


# ---------------------------------------------------------------- path

_TOKEN_RE = re.compile(r"([MmZzLlHhVvCcSsQqTtAa])|(-?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?)")


def _tokenize(d):
    out = []
    for m in _TOKEN_RE.finditer(d or ""):
        if m.group(1):
            out.append(m.group(1))
        else:
            out.append(float(m.group(2)))
    return out


def _bezier3(p0, p1, p2, p3, n=24):
    pts = []
    for i in range(1, n + 1):
        t = i / n
        mt = 1 - t
        x = mt ** 3 * p0[0] + 3 * mt * mt * t * p1[0] + 3 * mt * t * t * p2[0] + t ** 3 * p3[0]
        y = mt ** 3 * p0[1] + 3 * mt * mt * t * p1[1] + 3 * mt * t * t * p2[1] + t ** 3 * p3[1]
        pts.append((x, y))
    return pts


def _bezier2(p0, p1, p2, n=20):
    pts = []
    for i in range(1, n + 1):
        t = i / n
        mt = 1 - t
        x = mt * mt * p0[0] + 2 * mt * t * p1[0] + t * t * p2[0]
        y = mt * mt * p0[1] + 2 * mt * t * p1[1] + t * t * p2[1]
        pts.append((x, y))
    return pts


def _arc_points(x1, y1, rx, ry, phi_deg, large, sweep, x2, y2, seg=32):
    """SVG 椭圆弧 → 折线点（端点参数化，见 SVG 规范 F.6）。"""
    if rx == 0 or ry == 0:
        return [(x2, y2)]
    rx, ry = abs(rx), abs(ry)
    phi = math.radians(phi_deg % 360)
    cp, sp = math.cos(phi), math.sin(phi)
    dx2, dy2 = (x1 - x2) / 2.0, (y1 - y2) / 2.0
    x1p = cp * dx2 + sp * dy2
    y1p = -sp * dx2 + cp * dy2
    lam = (x1p ** 2) / (rx ** 2) + (y1p ** 2) / (ry ** 2)
    if lam > 1:
        k = math.sqrt(lam)
        rx *= k
        ry *= k
    num = rx ** 2 * ry ** 2 - rx ** 2 * y1p ** 2 - ry ** 2 * x1p ** 2
    den = rx ** 2 * y1p ** 2 + ry ** 2 * x1p ** 2
    co = math.sqrt(max(0.0, num) / den) if den else 0.0
    if large == sweep:
        co = -co
    cxp = co * rx * y1p / ry
    cyp = -co * ry * x1p / rx
    cx = cp * cxp - sp * cyp + (x1 + x2) / 2.0
    cy = sp * cxp + cp * cyp + (y1 + y2) / 2.0

    def angle(ux, uy, vx, vy):
        n = math.hypot(ux, uy) * math.hypot(vx, vy)
        if n == 0:
            return 0.0
        a = math.acos(max(-1.0, min(1.0, (ux * vx + uy * vy) / n)))
        return -a if (ux * vy - uy * vx) < 0 else a

    ux, uy = (x1p - cxp) / rx, (y1p - cyp) / ry
    vx, vy = (-x1p - cxp) / rx, (-y1p - cyp) / ry
    theta1 = angle(1, 0, ux, uy)
    dtheta = angle(ux, uy, vx, vy)
    if not sweep and dtheta > 0:
        dtheta -= 2 * math.pi
    elif sweep and dtheta < 0:
        dtheta += 2 * math.pi
    pts = []
    for i in range(1, seg + 1):
        t = theta1 + dtheta * i / seg
        px = cx + rx * math.cos(t) * cp - ry * math.sin(t) * sp
        py = cy + rx * math.cos(t) * sp + ry * math.sin(t) * cp
        pts.append((px, py))
    return pts


def parse_path(d):
    """解析 path 的 d，返回 [(points, closed), ...]，曲线已采样为折线。"""
    toks = _tokenize(d)
    pos = 0
    subs = []
    pts = []
    cur = [0.0, 0.0]
    start = [0.0, 0.0]
    prev_c2 = None      # 上一段三次贝塞尔第二控制点（S 用）
    prev_q = None       # 上一段二次贝塞尔控制点（T 用）
    cmd = None

    def take():
        nonlocal pos
        if pos >= len(toks) or isinstance(toks[pos], str):
            raise ValueError("path 参数不足")
        v = float(toks[pos])
        pos += 1
        return v

    def add(p):
        pts.append((p[0], p[1]))

    def flush(closed):
        nonlocal pts
        if len(pts) >= 2:
            subs.append((list(pts), closed))
        elif len(pts) == 1 and closed:
            subs.append((list(pts), closed))
        pts = []

    while pos < len(toks):
        t = toks[pos]
        if isinstance(t, str):
            cmd = t
            pos += 1
        if cmd is None:
            break
        rel = cmd.islower()
        C = cmd.upper()
        if C == "M":
            x, y = take(), take()
            if rel:
                x += cur[0]; y += cur[1]
            flush(False)
            cur = [x, y]; start = [x, y]
            add(cur)
            cmd = "l" if rel else "L"
            prev_c2 = prev_q = None
        elif C == "L":
            x, y = take(), take()
            if rel:
                x += cur[0]; y += cur[1]
            cur = [x, y]; add(cur)
            prev_c2 = prev_q = None
        elif C == "H":
            x = take()
            if rel:
                x += cur[0]
            cur = [x, cur[1]]; add(cur)
            prev_c2 = prev_q = None
        elif C == "V":
            y = take()
            if rel:
                y += cur[1]
            cur = [cur[0], y]; add(cur)
            prev_c2 = prev_q = None
        elif C == "C":
            x1, y1, x2, y2, x, y = (take() for _ in range(6))
            if rel:
                x1 += cur[0]; y1 += cur[1]; x2 += cur[0]; y2 += cur[1]
                x += cur[0]; y += cur[1]
            pts.extend(_bezier3(tuple(cur), (x1, y1), (x2, y2), (x, y)))
            prev_c2 = (x2, y2); prev_q = None
            cur = [x, y]
        elif C == "S":
            x2, y2, x, y = (take() for _ in range(4))
            if rel:
                x2 += cur[0]; y2 += cur[1]; x += cur[0]; y += cur[1]
            if prev_c2 is None:
                x1, y1 = cur
            else:
                x1 = 2 * cur[0] - prev_c2[0]; y1 = 2 * cur[1] - prev_c2[1]
            pts.extend(_bezier3(tuple(cur), (x1, y1), (x2, y2), (x, y)))
            prev_c2 = (x2, y2); prev_q = None
            cur = [x, y]
        elif C == "Q":
            x1, y1, x, y = (take() for _ in range(4))
            if rel:
                x1 += cur[0]; y1 += cur[1]; x += cur[0]; y += cur[1]
            pts.extend(_bezier2(tuple(cur), (x1, y1), (x, y)))
            prev_q = (x1, y1); prev_c2 = None
            cur = [x, y]
        elif C == "T":
            x, y = take(), take()
            if rel:
                x += cur[0]; y += cur[1]
            if prev_q is None:
                x1, y1 = cur
            else:
                x1 = 2 * cur[0] - prev_q[0]; y1 = 2 * cur[1] - prev_q[1]
            pts.extend(_bezier2(tuple(cur), (x1, y1), (x, y)))
            prev_q = (x1, y1); prev_c2 = None
            cur = [x, y]
        elif C == "A":
            rx, ry, rot, large, sweep, x, y = (take() for _ in range(7))
            if rel:
                x += cur[0]; y += cur[1]
            pts.extend(_arc_points(cur[0], cur[1], rx, ry, rot, int(large),
                                   int(sweep), x, y))
            prev_c2 = prev_q = None
            cur = [x, y]
        elif C == "Z":
            flush(True)
            cur = list(start)
            prev_c2 = prev_q = None
            cmd = None
        else:
            break
    flush(False)
    return subs


# ---------------------------------------------------------------- 样式

def _style_dict(el):
    """合并 style="a:b;c:d" 与直接属性。"""
    st = {}
    style = el.get("style")
    if style:
        for part in style.split(";"):
            if ":" in part:
                k, v = part.split(":", 1)
                st[k.strip().lower()] = v.strip()
    for k, v in el.attrib.items():
        if k != "style" and not k.startswith("{"):
            st.setdefault(k.lower(), v)
    return st


def _num(value, base=None, default=0.0):
    """长度解析：支持 100 / 100px / 50%（base 提供百分比基准）。"""
    if value is None:
        return default
    s = str(value).strip()
    if s.endswith("%"):
        try:
            return float(s[:-1]) / 100.0 * (base if base else 0.0)
        except ValueError:
            return default
    s = re.sub(r"(px|pt|mm|cm|in|em|ex)$", "", s)
    try:
        return float(s)
    except ValueError:
        return default


# ---------------------------------------------------------------- 渲染

def render_svg(svg_text, size, fit="contain", supersample=3, font_path=None):
    """把 SVG 文本渲染成 RGBA 位图。

    size        目标画布 (宽, 高)，像素
    返回        PIL RGBA Image，尺寸 == size
    """
    W, H = int(size[0]), int(size[1])
    if W <= 0 or H <= 0:
        raise ValueError("目标尺寸必须为正")
    ss = max(1, int(supersample))
    # 安全：SVG 来自模型/外部文件，禁掉实体声明并剥掉 DOCTYPE（防 XXE / 实体炸弹）
    if "<!ENTITY" in svg_text.upper():
        raise ValueError("SVG 中含实体声明（<!ENTITY），出于安全未渲染")
    svg_text = re.sub(r"<!DOCTYPE[^>]*(\[[^\]]*\])?[^>]*>", "", svg_text, flags=re.I | re.S)
    root = ET.fromstring(svg_text)

    vb = root.get("viewBox")
    if vb:
        parts = [float(v) for v in re.split(r"[,\s]+", vb.strip()) if v]
        vx, vy, vw, vh = (parts + [0, 0, W, H])[:4]
    else:
        vx, vy = 0.0, 0.0
        vw = _num(root.get("width"), W, float(W)) or float(W)
        vh = _num(root.get("height"), H, float(H)) or float(H)
    if vw <= 0 or vh <= 0:
        vw, vh = float(W), float(H)

    if fit == "stretch":
        sx, sy = W / vw, H / vh
        tx, ty = -vx * sx, -vy * sy
    else:
        s = min(W / vw, H / vh) if fit == "contain" else max(W / vw, H / vh)
        sx = sy = s
        tx = (W - vw * s) / 2.0 - vx * s
        ty = (H - vh * s) / 2.0 - vy * s
    base = (sx, 0.0, 0.0, sy, tx, ty)

    img = Image.new("RGBA", (W * ss, H * ss), (0, 0, 0, 0))
    draw = ImageDraw.Draw(img, "RGBA")
    ctx = {"draw": draw, "ss": ss, "font_path": font_path, "size": (W, H)}

    for child in list(root):
        _draw_node(child, base, {"fill": (0, 0, 0, 255), "stroke": None,
                                 "stroke_width": 1.0, "opacity": 1.0}, ctx)

    if ss > 1:
        img = img.resize((W, H), Image.LANCZOS)
    return img


def _draw_node(el, mat, inherit, ctx):
    tag = el.tag.split("}")[-1]
    if tag in ("defs", "title", "desc", "metadata", "style", "clipPath",
               "mask", "pattern", "linearGradient", "radialGradient"):
        return
    st = _style_dict(el)
    local = dict(inherit)
    if "transform" in st:
        mat = mat_mul(mat, parse_transform(st["transform"]))
    for key in ("fill", "stroke"):
        if key in st:
            local[key] = parse_color(st[key], None if key == "stroke" else (0, 0, 0, 255))
    if "stroke-width" in st:
        local["stroke_width"] = _num(st["stroke-width"], None, 1.0)
    if "opacity" in st:
        try:
            local["opacity"] = float(st["opacity"])
        except ValueError:
            pass

    op = local.get("opacity", 1.0)
    if "fill-opacity" in st:
        try:
            op_fill = float(st["fill-opacity"])
        except ValueError:
            op_fill = 1.0
    else:
        op_fill = 1.0
    if "stroke-opacity" in st:
        try:
            op_stroke = float(st["stroke-opacity"])
        except ValueError:
            op_stroke = 1.0
    else:
        op_stroke = 1.0

    fill = _with_alpha(local.get("fill"), op * op_fill)
    stroke = _with_alpha(local.get("stroke"), op * op_stroke)
    sw = local.get("stroke_width", 1.0)
    scale = mat_scale(mat) * ctx["ss"]
    width = max(1, int(round(sw * scale))) if sw > 0 else 0
    draw = ctx["draw"]

    if tag == "g":
        for child in list(el):
            _draw_node(child, mat, local, ctx)
        return

    if tag == "path":
        d = el.get("d")
        if not d:
            return
        for points, closed in parse_path(d):
            tp = [mat_apply(mat, x, y) for x, y in points]
            tp = [(x * ctx["ss"], y * ctx["ss"]) for x, y in tp]
            if closed and fill is not None and len(tp) >= 3:
                draw.polygon(tp, fill=fill)
            if stroke is not None and len(tp) >= 2:
                if closed and len(tp) >= 3:
                    tp = tp + [tp[0]]
                draw.line(tp, fill=stroke, width=width, joint="curve")
        return

    if tag == "rect":
        x = _num(st.get("x"), ctx["size"][0], 0.0)
        y = _num(st.get("y"), ctx["size"][1], 0.0)
        w = _num(st.get("width"), ctx["size"][0], 0.0)
        h = _num(st.get("height"), ctx["size"][1], 0.0)
        rx = _num(st.get("rx"), None, 0.0)
        pts = [(x, y), (x + w, y), (x + w, y + h), (x, y + h)]
        tp = [(mat_apply(mat, px, py)) for px, py in pts]
        tp = [(px * ctx["ss"], py * ctx["ss"]) for px, py in tp]
        if rx > 0:
            rad = int(rx * scale)
            if fill is not None:
                draw.rounded_rectangle(tp, radius=rad, fill=fill,
                                       outline=stroke, width=width)
            elif stroke is not None:
                draw.rounded_rectangle(tp, radius=rad, outline=stroke, width=width)
        else:
            if fill is not None or stroke is not None:
                draw.polygon(tp, fill=fill, outline=stroke)
            if stroke is not None and width > 1:
                draw.line(tp + [tp[0]], fill=stroke, width=width, joint="curve")
        return

    if tag in ("circle", "ellipse"):
        cx = _num(st.get("cx"), ctx["size"][0], 0.0)
        cy = _num(st.get("cy"), ctx["size"][1], 0.0)
        if tag == "circle":
            r = _num(st.get("r"), None, 0.0)
            rx = ry = r
        else:
            rx = _num(st.get("rx"), None, 0.0)
            ry = _num(st.get("ry"), None, 0.0)
        pts = []
        for i in range(72):
            a = 2 * math.pi * i / 72
            pts.append((cx + rx * math.cos(a), cy + ry * math.sin(a)))
        tp = [(mat_apply(mat, px, py)) for px, py in pts]
        tp = [(px * ctx["ss"], py * ctx["ss"]) for px, py in tp]
        if fill is not None or stroke is not None:
            draw.polygon(tp, fill=fill)
        if stroke is not None:
            draw.line(tp + [tp[0]], fill=stroke, width=width, joint="curve")
        return

    if tag in ("line", "polyline", "polygon"):
        if tag == "line":
            x1 = _num(st.get("x1"), ctx["size"][0], 0.0)
            y1 = _num(st.get("y1"), ctx["size"][1], 0.0)
            x2 = _num(st.get("x2"), ctx["size"][0], 0.0)
            y2 = _num(st.get("y2"), ctx["size"][1], 0.0)
            raw = [(x1, y1), (x2, y2)]
        else:
            raw = []
            for pair in re.findall(r"(-?[\d.]+)[,\s]+(-?[\d.]+)",
                                   st.get("points", "")):
                raw.append((float(pair[0]), float(pair[1])))
        closed = tag == "polygon"
        tp = [(mat_apply(mat, px, py)) for px, py in raw]
        tp = [(px * ctx["ss"], py * ctx["ss"]) for px, py in tp]
        if closed and fill is not None and len(tp) >= 3:
            draw.polygon(tp, fill=fill)
        if stroke is not None and len(tp) >= 2:
            draw.line(tp + ([tp[0]] if closed else []), fill=stroke,
                      width=width, joint="curve")
        return

    if tag == "text":
        txt = "".join(el.itertext()).strip()
        if not txt:
            return
        x = _num(st.get("x"), ctx["size"][0], 0.0)
        y = _num(st.get("y"), ctx["size"][1], 0.0)
        fsize = _num(st.get("font-size"), None, 16.0)
        anchor = st.get("text-anchor", "start")
        path = find_cjk_font(ctx.get("font_path") or st.get("font-family"))
        px_size = max(1, int(round(fsize * scale)))
        try:
            font = ImageFont.truetype(path, px_size) if path else ImageFont.load_default()
        except Exception:
            font = ImageFont.load_default()
        tx, ty = mat_apply(mat, x, y)
        tx, ty = tx * ctx["ss"], ty * ctx["ss"]
        anchor_map = {"start": "ls", "middle": "ms", "end": "rs"}
        try:
            draw.text((tx, ty), txt, font=font,
                      fill=fill if fill is not None else (0, 0, 0, 255),
                      anchor=anchor_map.get(anchor, "ls"))
        except Exception:
            draw.text((tx, ty), txt, font=font,
                      fill=fill if fill is not None else (0, 0, 0, 255))
        return

    # 其他未知元素：递归子节点
    for child in list(el):
        _draw_node(child, mat, local, ctx)


def _with_alpha(color, factor):
    if color is None:
        return None
    r, g, b, a = color
    return (r, g, b, max(0, min(255, int(round(a * max(0.0, min(1.0, factor)))))))
