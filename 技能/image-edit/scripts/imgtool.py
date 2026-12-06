#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""坚祥数字助理 · 图片基础编辑脚本（imgtool）

把常见的图片处理固化成一条条命令：裁剪、缩放、旋转、格式转换、马赛克、
涂鸦/圈框/箭头、加文字、叠加 SVG 矢量图层、多边形套索抠图、多图拼接、
加水印，以及 PDF 的页面渲染 / 单页裁切 / 叠加图片与文字图层。

只依赖随软件分发的便携运行时（Pillow / numpy / OpenCV / pypdf / pypdfium2），
客户电脑无需安装任何东西。结果以 JSON 打到标准输出（非 ASCII 转义）。

用法示例：
  python imgtool.py info  a.jpg
  python imgtool.py crop  a.jpg --box 100,100,600,400
  python imgtool.py crop  a.jpg --trim --margin 8
  python imgtool.py resize a.jpg --max-side 1600
  python imgtool.py rotate a.jpg --angle 1.5 --fit crop
  python imgtool.py convert a.jpg --to png
  python imgtool.py pixelate a.jpg --box 200,200,400,300 --blocks 12
  python imgtool.py text a.jpg --text "注意这里" --at br --size 40 --color red
  python imgtool.py svg  a.jpg --svg draw.svg --box 0,0,100%,100%
  python imgtool.py annotate a.jpg --ops ops.json
  python imgtool.py lasso a.jpg --points "10,10 200,20 180,220"
  python imgtool.py wand  a.jpg --at 20,20 --tolerance 24 --trim      # 魔棒抠图
  python imgtool.py stitch a.jpg b.jpg c.jpg --mode grid --cols 2 --gap 8
  python imgtool.py watermark a.jpg --text "内部资料" --pos br --opacity 0.35
  python imgtool.py pdf-render  doc.pdf --pages 1-2 --dpi 150
  python imgtool.py pdf-overlay doc.pdf --image logo.png --box 0.7,0.02,0.28,0.08
  python imgtool.py pdf-crop    doc.pdf --box 0.05,0.1,0.9,0.8
  python imgtool.py to-pdf a.jpg b.jpg --out 相册.pdf

约定：默认不覆盖原文件，输出为 <原名>_edit.<ext>；--out 可指定。
"""

import argparse
import json
import math
import os
import re
import sys
from pathlib import Path

from PIL import Image, ImageDraw, ImageFilter, ImageFont, ImageOps

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

from svg_render import find_cjk_font, parse_color, render_svg  # noqa: E402

IMAGE_EXT = {".png", ".jpg", ".jpeg", ".webp", ".bmp", ".tif", ".tiff", ".gif", ".avif"}
SAVE_FORMATS = {"jpg": "JPEG", "jpeg": "JPEG", "png": "PNG", "webp": "WEBP",
                "bmp": "BMP", "tif": "TIFF", "tiff": "TIFF", "pdf": "PDF",
                "gif": "GIF", "avif": "AVIF"}

# ----------------------------------------------------------------- 基础工具

def parse_color_arg(value, default=None):
    if value is None:
        return default
    c = parse_color(value, default)
    return c


def to_rgba(img):
    return img if img.mode == "RGBA" else img.convert("RGBA")


def load_image(path, keep_alpha=True):
    """打开图片并按 EXIF 方向摆正（手机照片常见旋转 90° 的坑）。"""
    img = Image.open(str(path))
    if img.format == "GIF":
        img.seek(0)
    try:
        img = ImageOps.exif_transpose(img)
    except Exception:
        pass
    if not keep_alpha and img.mode in ("RGBA", "LA", "P"):
        img = img.convert("RGB")
    return img


def save_image(img, path, quality=92, background=None):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    ext = path.suffix.lower().lstrip(".")
    fmt = SAVE_FORMATS.get(ext)
    if fmt is None:
        raise ValueError("不支持的输出扩展名：.%s" % ext)
    out = img
    if fmt in ("JPEG", "PDF", "BMP"):
        if out.mode in ("RGBA", "LA", "P"):
            out = out.convert("RGBA")
            bgc = parse_color_arg(background, (255, 255, 255, 255)) or (255, 255, 255, 255)
            bg = Image.new("RGB", out.size, bgc[:3])
            bg.paste(out, mask=out.split()[-1])
            out = bg
        elif out.mode != "RGB":
            out = out.convert("RGB")
    kwargs = {}
    if fmt == "JPEG":
        kwargs = dict(quality=int(quality), optimize=True, progressive=True)
    elif fmt == "WEBP":
        kwargs = dict(quality=int(quality), method=4)
    elif fmt == "PNG":
        kwargs = dict(optimize=True)
    out.save(str(path), fmt, **kwargs)
    return path


def _out_path(src, out=None, outdir=None, suffix="_edit", ext=None):
    src = Path(src)
    if out:
        return Path(out)
    e = ext or src.suffix
    name = src.stem + suffix + e
    return (Path(outdir) / name) if outdir else (src.parent / name)


def parse_size_arg(s, size=None):
    """'1200x800' / '1200,800' / [1200, 800] → (1200, 800)"""
    raw = list(s) if isinstance(s, (list, tuple)) else re.split(r"[x,×\s]+", str(s).strip())
    nums = [int(float(v)) for v in raw if str(v).strip()]
    if len(nums) != 2:
        raise ValueError("尺寸要写成 宽x高，例如 1200x800")
    return nums[0], nums[1]


POS_NAMES = {
    "tl": (0.0, 0.0), "top-left": (0.0, 0.0),
    "tc": (0.5, 0.0), "top": (0.5, 0.0),
    "tr": (1.0, 0.0), "top-right": (1.0, 0.0),
    "lc": (0.0, 0.5), "left": (0.0, 0.5), "c": (0.5, 0.5), "center": (0.5, 0.5),
    "rc": (1.0, 0.5), "right": (1.0, 0.5),
    "bl": (0.0, 1.0), "bottom-left": (0.0, 1.0),
    "bc": (0.5, 1.0), "bottom": (0.5, 1.0),
    "br": (1.0, 1.0), "bottom-right": (1.0, 1.0),
}


def parse_point(s, size):
    """'120,80' / '50%,30%' / 'br' / [120, 80] → (x, y) 像素坐标（左上角为 0,0）。"""
    W, H = size
    if isinstance(s, (list, tuple)):
        parts = [str(v).strip() for v in s]
    else:
        t = str(s).strip().lower()
        if t in POS_NAMES:
            fx, fy = POS_NAMES[t]
            return int(W * fx), int(H * fy)
        parts = [v for v in re.split(r"[,\s]+", t) if v]
    if len(parts) != 2:
        raise ValueError("坐标要写成 x,y 或位置名（如 br、c）")
    vals = []
    for i, p in enumerate(parts):
        base = W if i == 0 else H
        if p.endswith("%"):
            vals.append(float(p[:-1]) / 100.0 * base)
        else:
            v = float(p)
            vals.append(v + base if v < 0 else v)   # 负值 = 从右/下边缘算
    return int(round(vals[0])), int(round(vals[1]))


def parse_box(s, size):
    """'x1,y1,x2,y2' 或 [x1,y1,x2,y2]（支持 % 与负值）→ (left, top, right, bottom)。"""
    W, H = size
    if isinstance(s, (list, tuple)):
        parts = [str(v).strip() for v in s]
    else:
        parts = [v for v in re.split(r"[,\s]+", str(s).strip()) if v]
    if len(parts) != 4:
        raise ValueError("区域要写成 x1,y1,x2,y2（支持百分比与负值）")
    vals = []
    for i, p in enumerate(parts):
        base = W if i % 2 == 0 else H
        if p.endswith("%"):
            f = float(p[:-1]) / 100.0
            vals.append(f * base if f >= 0 else base + f * base)
        else:
            v = float(p)
            vals.append(v if v >= 0 else base + v)
    x1, y1, x2, y2 = vals
    x1, x2 = sorted((x1, x2))
    y1, y2 = sorted((y1, y2))
    box = (max(0, int(round(x1))), max(0, int(round(y1))),
           min(W, int(round(x2))), min(H, int(round(y2))))
    if box[2] <= box[0] or box[3] <= box[1]:
        raise ValueError("区域为空或超出画布：%s" % (box,))
    return box


def _norm_box(s):
    """归一化页面区域 x1,y1,x2,y2（0~1，左上原点）：排序并夹到页面内。"""
    parts = [float(v) for v in re.split(r"[,\s]+", str(s).strip()) if v]
    if len(parts) != 4:
        raise ValueError("区域要写成 x1,y1,x2,y2（0~1 之间的比例，左上原点）")
    x1, y1, x2, y2 = parts
    x1, x2 = sorted((max(0.0, min(1.0, x1)), max(0.0, min(1.0, x2))))
    y1, y2 = sorted((max(0.0, min(1.0, y1)), max(0.0, min(1.0, y2))))
    if x2 - x1 <= 0 or y2 - y1 <= 0:
        raise ValueError("区域为空：x1 须小于 x2、y1 须小于 y2")
    return x1, y1, x2, y2


def get_font(size, font_path=None, bold=False):
    path = font_path
    if path and bold:
        cand = str(path).replace(".ttf", "bd.ttf").replace("msyh.ttc", "msyhbd.ttc")
        if os.path.exists(cand):
            path = cand
    if not path:
        path = find_cjk_font()
    try:
        return ImageFont.truetype(str(path), int(size))
    except Exception:
        return ImageFont.load_default()


def text_size(draw, text, font):
    try:
        box = draw.textbbox((0, 0), text, font=font)
        return box[2] - box[0], box[3] - box[1]
    except Exception:
        return len(text) * font.size // 2, font.size


def wrap_text(text, font, draw, max_width):
    """按像素宽度折行（中英混排近似处理：逐字符累加宽度）。"""
    lines = []
    for raw in str(text).split("\n"):
        cur = ""
        for ch in raw:
            trial = cur + ch
            w, _ = text_size(draw, trial, font)
            if w > max_width and cur:
                lines.append(cur)
                cur = ch
            else:
                cur = trial
        lines.append(cur)
    return lines


def draw_text_block(draw, text, xy, font, fill, anchor="lt", bg=None,
                    padding=6, stroke_width=0, stroke_fill=None, align="left"):
    x, y = xy
    tw, th = text_size(draw, text, font)
    if bg is not None:
        draw.rectangle([x - padding, y - padding, x + tw + padding, y + th + padding],
                       fill=bg)
    # Pillow 的 anchor 不支持多行文本，多行时退回左上角对齐
    use_anchor = None if "\n" in str(text) else anchor
    kwargs = {}
    if stroke_width:
        kwargs = dict(stroke_width=stroke_width, stroke_fill=stroke_fill)
    if use_anchor:
        draw.text((x, y), text, font=font, fill=fill, anchor=use_anchor, **kwargs)
    else:
        draw.multiline_text((x, y), text, font=font, fill=fill,
                            spacing=max(2, int(getattr(font, "size", 16) * 0.25)), **kwargs)


# ----------------------------------------------------------------- 图元绘制

def pixelate_region(img, box, blocks=12):
    """区域马赛克：先缩成 blocks 宽再放大回去。"""
    x1, y1, x2, y2 = box
    region = img.crop(box)
    w = max(1, int(blocks) if blocks >= 2 else 2)
    h = max(1, int(round(w * region.height / max(1, region.width))))
    small = region.resize((w, h), Image.BILINEAR)
    big = small.resize(region.size, Image.NEAREST)
    img.paste(big, (x1, y1))
    return img


def blur_region(img, box, radius=12):
    x1, y1, x2, y2 = box
    region = img.crop(box).filter(ImageFilter.GaussianBlur(radius))
    img.paste(region, (x1, y1))
    return img


def draw_arrow(draw, p1, p2, color, width):
    x1, y1 = p1
    x2, y2 = p2
    draw.line([p1, p2], fill=color, width=width, joint="curve")
    ang = math.atan2(y2 - y1, x2 - x1)
    head = max(8, width * 4)
    for delta in (math.radians(155), math.radians(-155)):
        draw.line([p2, (x2 + head * math.cos(ang + delta),
                        y2 + head * math.sin(ang + delta))],
                  fill=color, width=width, joint="curve")


def apply_ops(img, ops, ctx=None):
    """在一张 RGBA 图上依次执行操作列表（annotate 命令的核心）。"""
    ctx = ctx or {}
    img = to_rgba(img)
    W, H = img.size
    draw = ImageDraw.Draw(img, "RGBA")

    ss = max(1, int(ctx.get("supersample", 4) or 1))

    def paint(box, fn, col, opac=None):
        """在 box 范围内超采样画一个单色形状；画完刷新 draw（img 被就地改过）。"""
        nonlocal draw
        _paint_mask(img, box, ss, fn, col,
                    opacity if opac is None else opac, blend)
        draw = ImageDraw.Draw(img, "RGBA")

    for i, op in enumerate(ops):
        if not isinstance(op, dict):
            raise ValueError("第 %d 个操作不是对象" % (i + 1))
        kind = str(op.get("op") or op.get("type") or "").strip().lower()
        color = parse_color_arg(op.get("color", op.get("stroke")), (255, 0, 0, 255))
        width = int(op.get("width", op.get("stroke_width", 4)) or 4)
        blend = str(op.get("blend", "normal")).strip().lower()
        opacity = op.get("opacity")
        opacity = 1.0 if opacity is None else max(0.0, min(1.0, float(opacity)))
        if color is not None and color[3] < 255:      # 颜色自带透明度也算进不透明度
            opacity = opacity * color[3] / 255.0

        if kind in ("rect", "rectangle", "box", "frame"):
            x1, y1, x2, y2 = parse_box(op["box"], (W, H))
            fill = parse_color_arg(op.get("fill"), None)
            radius = int(op["radius"]) if op.get("radius") else 0
            pad = width + 4
            box = (x1 - pad, y1 - pad, x2 + pad, y2 + pad)
            if fill is not None:
                paint(box, lambda d, P, s: d.rounded_rectangle(
                    [P((x1, y1)), P((x2, y2))], radius=radius * s, fill=255)
                    if radius else d.rectangle([P((x1, y1)), P((x2, y2))], fill=255), fill)
            paint(box, lambda d, P, s: d.rounded_rectangle(
                [P((x1, y1)), P((x2, y2))], radius=radius * s,
                outline=255, width=max(1, int(round(width * s))))
                if radius else d.rectangle([P((x1, y1)), P((x2, y2))],
                                           outline=255, width=max(1, int(round(width * s)))), color)

        elif kind in ("circle", "ellipse"):
            if "box" in op:
                x1, y1, x2, y2 = parse_box(op["box"], (W, H))
            else:
                cx, cy = parse_point(op.get("center", "c"), (W, H))
                rx = int(op.get("radius", op.get("rx", 40)))
                ry = int(op.get("ry", rx))
                x1, y1, x2, y2 = cx - rx, cy - ry, cx + rx, cy + ry
            fill = parse_color_arg(op.get("fill"), None)
            pad = width + 4
            box = (x1 - pad, y1 - pad, x2 + pad, y2 + pad)
            if fill is not None:
                paint(box, lambda d, P, s: d.ellipse(
                    [P((x1, y1)), P((x2, y2))], fill=255), fill)
            paint(box, lambda d, P, s: d.ellipse(
                [P((x1, y1)), P((x2, y2))], outline=255,
                width=max(1, int(round(width * s)))), color)

        elif kind in ("line", "polyline", "arrow", "doodle", "freehand"):
            pts = [parse_point(p, (W, H)) for p in op["points"]]
            pad = max(8, width * 4) + width + 4 if kind == "arrow" else width + 4
            xs = [p[0] for p in pts]
            ys = [p[1] for p in pts]
            box = (min(xs) - pad, min(ys) - pad, max(xs) + pad, max(ys) + pad)
            if kind == "arrow" and len(pts) >= 2:
                paint(box, lambda d, P, s: draw_arrow(
                    d, P(pts[0]), P(pts[-1]), 255, max(1, int(round(width * s)))), color)
            else:
                paint(box, lambda d, P, s: d.line(
                    [P(p) for p in pts], fill=255,
                    width=max(1, int(round(width * s))), joint="curve"), color)

        elif kind == "polygon":
            pts = [parse_point(p, (W, H)) for p in op["points"]]
            fill = parse_color_arg(op.get("fill"), None)
            pad = width + 4
            xs = [p[0] for p in pts]
            ys = [p[1] for p in pts]
            box = (min(xs) - pad, min(ys) - pad, max(xs) + pad, max(ys) + pad)
            if fill is not None:
                paint(box, lambda d, P, s: d.polygon([P(p) for p in pts], fill=255), fill)
            if color is not None and width > 0:
                paint(box, lambda d, P, s: d.line(
                    [P(p) for p in pts + [pts[0]]], fill=255,
                    width=max(1, int(round(width * s))), joint="curve"), color)

        elif kind in ("leader", "callout"):
            # 标注引线：文字在起点一侧，线拉到终点，可选在终点画个小圆点
            pts = [parse_point(p, (W, H)) for p in op.get("points", [])]
            if len(pts) < 2:
                raise ValueError("leader 需要 points: [[起点x,起点y],[终点x,终点y]]")
            p1, p2 = pts[0], pts[-1]
            dot = float(op.get("dot", 0) or 0)
            gap = int(op.get("gap", 6))
            pad = width + 4
            box = (min(p1[0], p2[0]) - pad, min(p1[1], p2[1]) - pad,
                   max(p1[0], p2[0]) + pad, max(p1[1], p2[1]) + pad)
            paint(box, lambda d, P, s: d.line(
                [P(p1), P(p2)], fill=255, width=max(1, int(round(width * s)))), color)
            if dot > 0:
                db = (p2[0] - dot - 2, p2[1] - dot - 2, p2[0] + dot + 2, p2[1] + dot + 2)
                paint(db, lambda d, P, s: d.ellipse(
                    [P((p2[0] - dot, p2[1] - dot)), P((p2[0] + dot, p2[1] + dot))], fill=255), color)
            text = str(op.get("text", "")).strip()
            if text:
                size = int(op.get("text_size") or op.get("size") or max(14, min(W, H) // 40))
                font = get_font(size, op.get("font"), bool(op.get("bold")))
                tcolor = parse_color_arg(op.get("text_color"), color) or color
                bg = parse_color_arg(op.get("bg"), None)
                anchor, xy = ("lm", (p1[0] + gap, p1[1])) if p1[0] >= p2[0] \
                    else ("rm", (p1[0] - gap, p1[1]))
                draw_text_block(draw, text, xy, font, tcolor, anchor=anchor, bg=bg,
                                padding=int(op.get("padding", 4)),
                                stroke_width=int(op.get("outline_width", 0)),
                                stroke_fill=parse_color_arg(op.get("outline"), None))

        elif kind in ("pixelate", "mosaic"):
            x1, y1, x2, y2 = parse_box(op["box"], (W, H))
            pixelate_region(img, (x1, y1, x2, y2), int(op.get("blocks", 12)))
            draw = ImageDraw.Draw(img, "RGBA")

        elif kind == "blur":
            x1, y1, x2, y2 = parse_box(op["box"], (W, H))
            blur_region(img, (x1, y1, x2, y2), float(op.get("radius", 12)))
            draw = ImageDraw.Draw(img, "RGBA")

        elif kind == "text":
            size = int(op.get("size") or max(14, min(W, H) // 22))
            font = get_font(size, op.get("font"), bool(op.get("bold")))
            if "at" in op:
                x, y = parse_point(op["at"], (W, H))
            else:
                x, y = parse_point(op.get("pos", "tl"), (W, H))
                if op.get("pos", "tl").lower() in POS_NAMES and op.get("pos", "tl").lower() in ("br", "bc", "bl", "rc", "right"):
                    tw, th = text_size(draw, op["text"], font)
                    x -= tw + int(op.get("margin", 12))
                    y -= th + int(op.get("margin", 12))
            txt = str(op["text"])
            maxw = op.get("max_width")
            if maxw:
                txt = "\n".join(wrap_text(txt, font, draw, int(maxw)))
            bg = parse_color_arg(op.get("bg", op.get("background")), None)
            draw_text_block(draw, txt, (x, y), font, color, bg=bg,
                            padding=int(op.get("padding", 6)),
                            stroke_width=int(op.get("outline_width", 0)),
                            stroke_fill=parse_color_arg(op.get("outline"), None))

        elif kind == "svg":
            svg_text = op.get("svg")
            if not svg_text and op.get("file"):
                svg_text = Path(op["file"]).read_text(encoding="utf-8")
            if not svg_text:
                raise ValueError("svg 操作需要 'svg'（SVG 文本）或 'file'（SVG 文件）")
            if "box" in op:
                x1, y1, x2, y2 = parse_box(op["box"], (W, H))
                bw, bh = x2 - x1, y2 - y1
            else:
                x1 = y1 = 0
                bw, bh = W, H
            layer = render_svg(svg_text, (bw, bh),
                               fit=op.get("fit", "contain"),
                               supersample=int(op.get("supersample", 3)),
                               font_path=op.get("font"))
            img.alpha_composite(layer, dest=(x1, y1))
            draw = ImageDraw.Draw(img, "RGBA")

        elif kind == "image":
            src = Path(op["image"])
            stamp = load_image(src)
            if "box" in op:
                x1, y1, x2, y2 = parse_box(op["box"], (W, H))
                stamp = _fit_into(stamp, (x2 - x1, y2 - y1), op.get("fit", "contain"))
                img.alpha_composite(to_rgba(stamp), dest=(x1, y1))
            else:
                x, y = parse_point(op.get("at", "br"), (W, H))
                if op.get("scale"):
                    s = float(op["scale"])
                    stamp = stamp.resize((max(1, int(stamp.width * s)),
                                          max(1, int(stamp.height * s))), Image.LANCZOS)
                if op.get("opacity") is not None:
                    alpha = stamp.convert("RGBA").split()[-1].point(
                        lambda v: int(v * float(op["opacity"])))
                    stamp = stamp.convert("RGBA")
                    stamp.putalpha(alpha)
                img.alpha_composite(to_rgba(stamp), dest=(x, y))
            draw = ImageDraw.Draw(img, "RGBA")

        else:
            raise ValueError("不认识的操作：%s" % (kind or "(空)"))

    return img


def _fit_into(img, size, fit="contain"):
    tw, th = size
    if fit == "stretch":
        return img.resize((tw, th), Image.LANCZOS)
    sx, sy = tw / img.width, th / img.height
    s = max(sx, sy) if fit == "cover" else min(sx, sy)
    resized = img.resize((max(1, int(img.width * s)), max(1, int(img.height * s))),
                         Image.LANCZOS)
    if fit == "cover":
        left = (resized.width - tw) // 2
        top = (resized.height - th) // 2
        return resized.crop((left, top, left + tw, top + th))
    canvas = Image.new("RGBA", (tw, th), (0, 0, 0, 0))
    canvas.alpha_composite(to_rgba(resized), dest=((tw - resized.width) // 2,
                                                   (th - resized.height) // 2))
    return canvas


def _bg_color_auto(img):
    """自动取背景色：四角各取 5x5 像素，按 16 级量化后取出现最多的那组的中位数（RGB）。"""
    import numpy as np
    arr = np.asarray(img.convert("RGB"))
    k = 5
    patches = [arr[:k, :k], arr[:k, -k:], arr[-k:, :k], arr[-k:, -k:]]
    px = np.concatenate([p.reshape(-1, 3) for p in patches]).astype(int)
    if len(px) == 0:
        return (255, 255, 255)
    q = px // 16
    keys = q[:, 0] * 256 + q[:, 1] * 16 + q[:, 2]
    vals, counts = np.unique(keys, return_counts=True)
    sel = px[keys == vals[int(np.argmax(counts))]]
    med = np.median(sel, axis=0).astype(int)
    return tuple(int(v) for v in med)


def _content_bbox(img, bg=None, tolerance=12):
    """内容范围 (x1,y1,x2,y2)：有透明通道按 alpha 判；否则按「与背景色的通道差 > tolerance」判。
    只认 2x2 以上成块的像素，JPEG 孤立噪点不会把范围撑大。全空返回 None。"""
    import numpy as np
    if "A" in img.getbands():
        arr = np.asarray(img.convert("RGBA"))
        m = arr[..., 3] > 12
    else:
        rgb = np.asarray(img.convert("RGB")).astype(int)
        if bg is None:
            bg = _bg_color_auto(img)
        m = np.abs(rgb - np.array(bg[:3], dtype=int)).max(axis=2) > int(tolerance)
    if m.shape[0] > 1 and m.shape[1] > 1:
        m = m[:-1, :-1] & m[1:, :-1] & m[:-1, 1:] & m[1:, 1:]
    ys, xs = np.where(m)
    if len(xs) == 0:
        return None
    return int(xs.min()), int(ys.min()), int(xs.max()) + 2, int(ys.max()) + 2


def _inscribed_rect(W, H, angle):
    """W×H 的矩形转 angle 度后，内部能放下的最大、且与原图同比例的轴对齐矩形尺寸。"""
    a = abs(float(angle)) % 90.0
    if a > 45.0:
        a = 90.0 - a
        W, H = H, W
    t = math.radians(a)
    r = W / float(H)
    s, c = math.sin(t), math.cos(t)
    # 内接矩形四角都要落在旋转后的矩形内：w·c + h·s ≤ W、w·s + h·c ≤ H（w = r·h）
    h = min(W / (r * c + s), H / (c + r * s))
    return max(1, int(math.floor(r * h))), max(1, int(math.floor(h)))


def _blend_layers(base, layer, blend="normal"):
    """把 layer（RGBA，同尺寸）按混合模式叠到 base（RGBA）上，返回新图。
    blend：normal / multiply / screen / darken / lighten。"""
    from PIL import ImageChops
    blend = (blend or "normal").strip().lower()
    if blend == "normal":
        out = base.copy()
        out.alpha_composite(layer)
        return out
    fns = {"multiply": ImageChops.multiply, "screen": ImageChops.screen,
           "darken": ImageChops.darker, "lighten": ImageChops.lighter}
    fn = fns.get(blend)
    if fn is None:
        raise ValueError("不认识的 blend：%s（normal/multiply/screen/darken/lighten）" % blend)
    a = layer.getchannel("A")
    b_rgb, l_rgb = base.convert("RGB"), layer.convert("RGB")
    rgb = Image.composite(fn(b_rgb, l_rgb), b_rgb, a)
    alpha = ImageChops.lighter(base.getchannel("A"), a)
    return Image.merge("RGBA", rgb.split() + (alpha,))


def _paint_mask(img, box, ss, painter, color, opacity=1.0, blend="normal"):
    """把单色形状画在放大 ss 倍的蒙版上再缩回（抗锯齿），按 opacity/blend 合成到 img。
    painter(draw, P, ss)：P 把图像坐标映射到瓦片坐标，在 draw 上画白色即"此处有墨"。"""
    if color is None or opacity <= 0:
        return img
    W, H = img.size
    x1, y1, x2, y2 = box
    x1, y1 = max(0, int(math.floor(x1))), max(0, int(math.floor(y1)))
    x2, y2 = min(W, int(math.ceil(x2))), min(H, int(math.ceil(y2)))
    if x2 <= x1 or y2 <= y1:
        return img
    tw, th = x2 - x1, y2 - y1
    ss = max(1, int(ss))
    mask = Image.new("L", (tw * ss, th * ss), 0)
    painter(ImageDraw.Draw(mask), lambda p: ((p[0] - x1) * ss, (p[1] - y1) * ss), ss)
    if ss > 1:
        mask = mask.resize((tw, th), Image.LANCZOS)
    if opacity < 1.0:
        mask = mask.point(lambda v: int(round(v * opacity)))
    layer = Image.new("RGBA", (tw, th), tuple(int(c) for c in color[:3]) + (0,))
    layer.putalpha(mask)
    img.paste(_blend_layers(img.crop((x1, y1, x2, y2)), layer, blend), (x1, y1))
    return img


def report(payload, out_file=None):
    text = json.dumps(payload, ensure_ascii=True, indent=2) + "\n"
    if out_file:
        Path(out_file).write_text(text, encoding="utf-8")
    sys.stdout.write(text)


# ----------------------------------------------------------------- 各子命令

def cmd_info(args):
    path = Path(args.input)
    img = Image.open(str(path))
    info = {
        "ok": True, "op": "info", "file": str(path),
        "format": img.format, "mode": img.mode, "size": list(img.size),
        "bytes": path.stat().st_size,
        "has_alpha": img.mode in ("RGBA", "LA") or "transparency" in img.info,
        "frames": getattr(img, "n_frames", 1),
        "dpi": img.info.get("dpi"),
        "exif_orientation": None,
    }
    try:
        exif = img.getexif()
        info["exif_orientation"] = exif.get(274)
    except Exception:
        pass
    report(info, args.report)


def cmd_crop(args):
    img = load_image(args.input)
    bb = None
    if args.trim:
        bg = parse_color_arg(args.background, None) if args.background else None
        bb = _content_bbox(img, bg, args.tolerance)
        if bb is None:
            raise ValueError("整张图都是背景色，找不到内容（可调大 --tolerance 或指定 --background）")
        mg = max(0, int(args.margin))
        W, H = img.size
        box = (max(0, bb[0] - mg), max(0, bb[1] - mg),
               min(W, bb[2] + mg), min(H, bb[3] + mg))
    elif args.aspect:
        aw, ah = (float(v) for v in re.split(r"[:x/]", args.aspect))
        W, H = img.size
        target = aw / ah
        cur = W / H
        if cur > target:      # 太宽 → 裁两边
            nw = int(round(H * target))
            left = {"left": 0, "right": W - nw}.get(args.gravity, (W - nw) // 2)
            box = (left, 0, left + nw, H)
        else:                 # 太高 → 裁上下
            nh = int(round(W / target))
            top = {"top": 0, "bottom": H - nh}.get(args.gravity, (H - nh) // 2)
            box = (0, top, W, top + nh)
    else:
        box = parse_box(args.box, img.size)
    out = img.crop(box)
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(out, dst, args.quality)
    report({"ok": True, "op": "crop", "src": str(args.input), "out": str(dst),
            "box": list(box), "size": list(out.size),
            "trim": bool(args.trim), "content_box": list(bb) if bb else None,
            "size_before": list(img.size), "bytes": Path(dst).stat().st_size}, args.report)


def cmd_resize(args):
    results = []
    fast = bool(getattr(args, "fast", False))
    for src in args.input:
        img = load_image(src)
        W, H = img.size
        if args.scale:
            nw, nh = max(1, int(W * args.scale)), max(1, int(H * args.scale))
        elif args.max_side:
            s = min(1.0, float(args.max_side) / max(W, H))
            nw, nh = max(1, int(W * s)), max(1, int(H * s))
        elif args.width and args.height:
            if args.exact:
                nw, nh = args.width, args.height
            else:
                s = min(args.width / W, args.height / H)
                nw, nh = max(1, int(W * s)), max(1, int(H * s))
        elif args.width:
            nw = args.width
            nh = max(1, int(H * nw / W))
        elif args.height:
            nh = args.height
            nw = max(1, int(W * nh / H))
        else:
            raise ValueError("resize 需要 --scale / --max-side / --width / --height 之一")
        if fast:
            # 大批量缩图走 OpenCV（INTER_AREA 更快，缩小时质量也好）
            import numpy as np
            import cv2
            arr = np.array(img.convert("RGBA") if img.mode in ("RGBA", "LA", "P")
                           else img.convert("RGB"))
            interp = cv2.INTER_AREA if (nw * nh) < (W * H) else cv2.INTER_CUBIC
            res = cv2.resize(arr, (nw, nh), interpolation=interp)
            out = Image.fromarray(res)
        else:
            out = img.resize((nw, nh), Image.LANCZOS)
        dst = _out_path(src, args.out if len(args.input) == 1 else None,
                        args.outdir)
        save_image(out, dst, args.quality)
        results.append({"src": str(src), "out": str(dst), "size": [nw, nh],
                        "size_before": [W, H], "bytes": Path(dst).stat().st_size})
    report({"ok": True, "op": "resize", "count": len(results), "results": results},
           args.report)


def cmd_rotate(args):
    img = load_image(args.input)
    W0, H0 = img.size
    box = None
    if args.flip:
        img = img.transpose(Image.FLIP_LEFT_RIGHT if args.flip == "h"
                            else Image.FLIP_TOP_BOTTOM)
    if args.angle:
        bg = parse_color_arg(args.background, (0, 0, 0, 0))
        if args.fit == "clip":
            img = img.rotate(float(args.angle), expand=False, resample=Image.BICUBIC,
                             fillcolor=bg)
        else:
            img = img.rotate(float(args.angle), expand=True, resample=Image.BICUBIC,
                             fillcolor=bg)
            if args.fit == "crop":
                w1, h1 = _inscribed_rect(W0, H0, float(args.angle))
                x1 = max(0, (img.width - w1) // 2)
                y1 = max(0, (img.height - h1) // 2)
                box = (x1, y1, min(img.width, x1 + w1), min(img.height, y1 + h1))
                img = img.crop(box)
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(img, dst, args.quality)
    report({"ok": True, "op": "rotate", "out": str(dst), "size": list(img.size),
            "angle": args.angle, "flip": args.flip, "fit": args.fit,
            "crop_box": list(box) if box else None,
            "bytes": Path(dst).stat().st_size}, args.report)


def cmd_convert(args):
    results = []
    for src in args.input:
        img = load_image(src)
        ext = "." + args.to.lower().lstrip(".")
        dst = _out_path(src, args.out if len(args.input) == 1 else None,
                        args.outdir, suffix="", ext=ext)
        save_image(img, dst, args.quality, args.background)
        results.append({"src": str(src), "out": str(dst),
                        "bytes": Path(dst).stat().st_size,
                        "size": list(img.size)})
    report({"ok": True, "op": "convert", "to": args.to, "count": len(results),
            "results": results}, args.report)


def cmd_pixelate(args):
    img = to_rgba(load_image(args.input))
    box = parse_box(args.box, img.size)
    pixelate_region(img, box, args.blocks)
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(img, dst, args.quality)
    report({"ok": True, "op": "pixelate", "out": str(dst), "box": list(box),
            "blocks": args.blocks, "bytes": Path(dst).stat().st_size}, args.report)


def cmd_text(args):
    img = to_rgba(load_image(args.input))
    W, H = img.size
    size = args.size or max(16, min(W, H) // 22)
    font = get_font(size, args.font, args.bold)
    draw = ImageDraw.Draw(img, "RGBA")
    txt = args.text
    if args.max_width:
        txt = "\n".join(wrap_text(txt, font, draw, args.max_width))
    x, y = parse_point(args.at, (W, H))
    tw, th = text_size(draw, txt, font)
    margin = args.margin
    pos = str(args.at).strip().lower()
    if pos in POS_NAMES:
        fx, fy = POS_NAMES[pos]
        x -= int(tw * fx) + (margin if fx == 1.0 else 0) - (margin if fx == 0.0 else 0)
        y -= int(th * fy) + (margin if fy == 1.0 else 0) - (margin if fy == 0.0 else 0)
    draw_text_block(draw, txt, (x, y), font, parse_color_arg(args.color, (255, 0, 0, 255)),
                    bg=parse_color_arg(args.bg, None), padding=args.padding,
                    stroke_width=args.outline_width,
                    stroke_fill=parse_color_arg(args.outline, None))
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(img, dst, args.quality)
    report({"ok": True, "op": "text", "out": str(dst), "at": [x, y],
            "font_size": size, "lines": txt.count("\n") + 1,
            "bytes": Path(dst).stat().st_size}, args.report)


def cmd_annotate(args):
    if args.ops:
        ops = json.loads(Path(args.ops).read_text(encoding="utf-8"))
    elif args.json:
        ops = json.loads(args.json)
    else:
        raise ValueError("需要 --ops <文件> 或 --json '<JSON>'")
    if isinstance(ops, dict):
        ops = ops.get("ops") or ops.get("operations") or [ops]
    img = to_rgba(load_image(args.input))
    out = apply_ops(img, ops, {"supersample": getattr(args, "supersample", 4)})
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(out, dst, args.quality)
    report({"ok": True, "op": "annotate", "out": str(dst), "ops": len(ops),
            "size": list(out.size), "bytes": Path(dst).stat().st_size}, args.report)


def cmd_svg(args):
    if args.svg:
        svg_text = Path(args.svg).read_text(encoding="utf-8")
    elif args.svg_text:
        svg_text = args.svg_text
    else:
        raise ValueError("需要 --svg <文件> 或 --svg-text '<SVG>'")
    img = to_rgba(load_image(args.input))
    W, H = img.size
    if args.box:
        x1, y1, x2, y2 = parse_box(args.box, (W, H))
        bw, bh = x2 - x1, y2 - y1
    else:
        x1 = y1 = 0
        bw, bh = W, H
    layer = render_svg(svg_text, (bw, bh), fit=args.fit,
                       supersample=args.supersample, font_path=args.font)
    img.alpha_composite(layer, dest=(x1, y1))
    dst = _out_path(args.input, args.out, args.outdir)
    save_image(img, dst, args.quality)
    report({"ok": True, "op": "svg", "out": str(dst), "box": [x1, y1, bw, bh],
            "fit": args.fit, "bytes": Path(dst).stat().st_size}, args.report)


def cmd_lasso(args):
    """多边形套索：把选区抠出来（可选羽化、反选、换背景）。"""
    img = to_rgba(load_image(args.input))
    pts = [parse_point(p, img.size) for p in re.split(r"[;\s]+", args.points.strip()) if p]
    if len(pts) < 3:
        raise ValueError("套索至少需要 3 个点，格式 \"x,y x,y x,y ...\"")
    mask = Image.new("L", img.size, 0)
    ImageDraw.Draw(mask).polygon(pts, fill=255)
    if args.feather:
        mask = mask.filter(ImageFilter.GaussianBlur(float(args.feather)))
    if args.invert:
        mask = ImageOps.invert(mask)
    # 语义：选区内的像素保留，选区外换成底色（默认透明）——即"抠出来"
    if args.background and str(args.background).lower() != "transparent":
        bgc = parse_color_arg(args.background, (255, 255, 255, 255)) or (255, 255, 255, 255)
        out = Image.new("RGBA", img.size, bgc)
    else:
        out = Image.new("RGBA", img.size, (0, 0, 0, 0))
    out.paste(img, (0, 0), mask)
    if args.bbox:
        out = out.crop(out.getbbox() or (0, 0, out.width, out.height))
    ext = ".png"
    dst = _out_path(args.input, args.out, args.outdir, suffix="_cut", ext=ext)
    save_image(out, dst, args.quality)
    report({"ok": True, "op": "lasso", "out": str(dst), "points": len(pts),
            "size": list(out.size), "invert": bool(args.invert),
            "feather": args.feather, "bytes": Path(dst).stat().st_size}, args.report)


def _parse_channels(spec, name):
    """'20,20,40' → [20, 20, 40]（三个 0~255 整数）。"""
    parts = [float(v) for v in re.split(r"[,\s]+", str(spec).strip()) if v]
    if len(parts) != 3:
        raise ValueError("%s 要写三个数（r,g,b）：%s" % (name, spec))
    return [int(max(0, min(255, v))) for v in parts]


def cmd_wand(args):
    """魔棒：从种子点按颜色相邻扩散出选区，再转透明 / 填色 / 只保留选区。
    种子点由看图的人（或模型）指定，就像拿魔棒在图上点一下；不传时从图片四边开始扩散（去背景）。"""
    import numpy as np
    try:
        import cv2
    except ImportError:
        raise ValueError("魔棒需要 OpenCV（便携运行时自带，请用技能的 python 解释器运行）")
    img = to_rgba(load_image(args.input))
    W, H = img.size
    rgb = np.array(img.convert("RGB"), dtype=np.uint8)   # 可写副本：cv2.floodFill 要求可写

    seeds = []
    if args.at:
        for tok in re.split(r"[;\s]+", str(args.at).strip()):
            if tok:
                seeds.append(parse_point(tok, (W, H)))

    tol = [max(0, min(255, int(args.tolerance)))] * 3
    if args.tol:
        tol = _parse_channels(args.tol, "--tol")
    lo = hi = None
    if args.range:
        parts = [p for p in re.split(r"\s*(?:-|~|\.\.)\s*", str(args.range).strip()) if p]
        if len(parts) != 2:
            raise ValueError('--range 要写成 "r1,g1,b1-r2,g2,b2"')
        lo = _parse_channels(parts[0], "--range 下限")
        hi = _parse_channels(parts[1], "--range 上限")
        if any(lo[k] > hi[k] for k in range(3)):
            raise ValueError("--range 的下限不能大于上限")
    ref = parse_color_arg(args.color, None) if args.color else None

    if not seeds:
        # 没给种子点：取四边「与边框主色相近」的像素当种子（去背景）。
        # 贴边但颜色不同的深色线条不会被选中，避免把主体啃掉。
        border_pts = ([(x, 0) for x in range(W)] + [(x, H - 1) for x in range(W)] +
                      [(0, y) for y in range(H)] + [(W - 1, y) for y in range(H)])
        border_rgb = np.array([rgb[y, x] for (x, y) in border_pts], dtype=int)
        med = np.median(border_rgb, axis=0)
        if lo is not None:
            crit = (np.array(lo, float) + np.array(hi, float)) / 2.0
            crit_tol = (np.array(hi, float) - np.array(lo, float)) / 2.0
        else:
            crit = np.array(ref[:3], float) if ref is not None else med
            crit_tol = np.array(tol, float)
        seeds = [p for p, c in zip(border_pts, border_rgb)
                 if all(abs(c[k] - crit[k]) <= crit_tol[k] for k in range(3))]
        if not seeds:
            raise ValueError("四边上找不到与 --color/--range 相近的像素，请改用 --at 指定种子点")

    mask = np.zeros((H + 2, W + 2), np.uint8)
    flags = (8 if args.diagonal else 4) | (255 << 8) | cv2.FLOODFILL_MASK_ONLY
    if not args.floating:
        flags |= cv2.FLOODFILL_FIXED_RANGE
    used, skipped = [], []
    if getattr(args, "global_all", False):
        # --global：不走扩散，整张图里与参考色相近的像素全算选中（线稿去白底常用）
        if ref is not None:
            base_c = np.array(ref[:3], float)
        elif lo is not None:
            base_c = (np.array(lo, float) + np.array(hi, float)) / 2.0
        else:
            base_c = np.array(_bg_color_auto(img), float)
        t_lo = np.array(lo, float) if lo is not None else base_c - np.array(tol, float)
        t_hi = np.array(hi, float) if lo is not None else base_c + np.array(tol, float)
        hit = ((rgb.astype(float) >= t_lo) & (rgb.astype(float) <= t_hi)).all(axis=2)
        mask[1:-1, 1:-1] = np.where(hit, 255, 0)
    for (x, y) in seeds:
        if getattr(args, "global_all", False):
            continue
        if not (0 <= x < W and 0 <= y < H) or mask[y + 1, x + 1]:
            continue
        c = rgb[y, x].astype(int)
        if args.floating:                 # 与相邻像素比：渐变/噪点底色也能一路扩散
            lo_d = up_d = tuple(tol)
        else:
            if ref is not None:           # 指定颜色：按 [色-容差, 色+容差] 比
                lo_abs = [ref[k] - tol[k] for k in range(3)]
                hi_abs = [ref[k] + tol[k] for k in range(3)]
            elif lo is not None:          # 直接给颜色范围
                lo_abs, hi_abs = lo, hi
            else:                         # 默认：按种子点自己的颜色
                lo_abs = [c[k] - tol[k] for k in range(3)]
                hi_abs = [c[k] + tol[k] for k in range(3)]
            if any(c[k] < lo_abs[k] or c[k] > hi_abs[k] for k in range(3)):
                skipped.append([int(x), int(y)])
                continue
            lo_d = tuple(int(c[k] - lo_abs[k]) for k in range(3))
            up_d = tuple(int(hi_abs[k] - c[k]) for k in range(3))
        cv2.floodFill(rgb, mask, (int(x), int(y)), 0, lo_d, up_d, flags)
        used.append([int(x), int(y)])

    sel = mask[1:-1, 1:-1].astype(bool)
    count = int(sel.sum())
    if count == 0:
        raise ValueError("没选到像素（种子点/--color 颜色不对？调大 --tolerance 换个点试试）")
    ys, xs = np.where(sel)
    sel_box = [int(xs.min()), int(ys.min()), int(xs.max()) + 1, int(ys.max()) + 1]

    ref_c = np.array(ref[:3], float) if ref is not None else np.median(rgb[sel], axis=0).astype(float)
    sel_f = sel.astype(np.float32)
    if not args.no_aa:
        # 只在选区外沿 3px 内、按颜色距离做半透明过渡：边界不锯齿，又不会把线条吃掉
        if lo is not None and ref is None:
            tl = np.maximum(1.0, (np.array(hi, float) - np.array(lo, float)) / 2.0)
        else:
            tl = np.maximum(1.0, np.array(tol, float))
        dn = (np.abs(rgb.astype(np.float32) - ref_c) / tl).max(axis=2)
        near = cv2.dilate(sel.astype(np.uint8), np.ones((7, 7), np.uint8)).astype(bool)
        soft = 1.0 - np.clip((dn - 1.0) / 0.35, 0.0, 1.0)
        sel_f = np.maximum(sel_f, (soft * near).astype(np.float32))
    if args.feather and args.feather > 0:
        sel_img = Image.fromarray((sel_f * 255).round().astype(np.uint8), "L")
        sel_f = (np.asarray(sel_img.filter(ImageFilter.GaussianBlur(float(args.feather))))
                 .astype(np.float32) / 255.0)
    if args.mask_out:
        Image.fromarray((sel_f * 255).round().astype(np.uint8), "L").save(str(args.mask_out))

    a0 = np.asarray(img.getchannel("A")).astype(np.float32) / 255.0
    if args.action == "transparent":          # 选区变透明（抠背景）
        out = img.copy()
        out.putalpha(Image.fromarray(((a0 * (1.0 - sel_f)) * 255).round()
                                     .astype(np.uint8), "L"))
    elif args.action == "keep":               # 只留选区，其余透明
        out = img.copy()
        out.putalpha(Image.fromarray(((a0 * sel_f) * 255).round()
                                     .astype(np.uint8), "L"))
    else:                                     # fill：选区涂成指定颜色
        fc = parse_color_arg(args.fill, (255, 255, 255, 255)) or (255, 255, 255, 255)
        w = sel_f[..., None]
        base = np.asarray(img.convert("RGB")).astype(np.float32)
        mixed = base * (1.0 - w) + np.array(fc[:3], np.float32) * w
        fa = fc[3] / 255.0 if len(fc) > 3 else 1.0
        a1 = a0 * (1.0 - sel_f) + fa * sel_f
        out = Image.fromarray(np.dstack([mixed, a1 * 255]).round().astype(np.uint8), "RGBA")

    if args.trim:
        bb = _content_bbox(out)
        if bb is not None:
            mg = max(0, int(args.margin))
            out = out.crop((max(0, bb[0] - mg), max(0, bb[1] - mg),
                            min(out.width, bb[2] + mg), min(out.height, bb[3] + mg)))

    dst = _out_path(args.input, args.out, args.outdir, suffix="_wand",
                    ext=None if args.out else ".png")
    if args.action in ("transparent", "keep") and dst.suffix.lower() in (".jpg", ".jpeg", ".bmp", ".pdf"):
        raise ValueError("魔棒结果是带透明的，请输出 png/webp/tif（存成 .jpg 会自动变白底）")
    save_image(out, dst, args.quality)
    report({"ok": True, "op": "wand", "src": str(args.input), "out": str(dst),
            "action": args.action, "seeds": used, "skipped_seeds": skipped,
            "color": [int(v) for v in ref_c], "tolerance": tol,
            "floating": bool(args.floating),
            "global": bool(getattr(args, "global_all", False)), "pixels": count,
            "percent": round(count * 100.0 / (W * H), 2), "selection_box": sel_box,
            "size_before": [W, H], "size": list(out.size),
            "bytes": Path(dst).stat().st_size}, args.report)


def cmd_stitch(args):
    imgs = [load_image(p) for p in args.input]
    if len(imgs) < 2:
        raise ValueError("拼接至少需要两张图")
    gap = args.gap
    bg = parse_color_arg(args.background, (255, 255, 255, 255))

    if args.mode == "h":
        target_h = args.height or min(im.height for im in imgs)
        scaled = [_fit_into(im, (int(im.width * target_h / im.height), target_h),
                            "stretch") for im in imgs]
        label_h = (max(12, int(target_h * 0.045)) + 14) if args.label else 0
        W = sum(im.width for im in scaled) + gap * (len(scaled) - 1)
        canvas = Image.new("RGBA", (W, target_h + label_h), bg)
        x = 0
        for im, src in zip(scaled, args.input):
            canvas.alpha_composite(to_rgba(im), dest=(x, 0))
            if args.label:
                _label(canvas, Path(src).name, (x, target_h), target_h, bg, args)
            x += im.width + gap
    elif args.mode == "v":
        target_w = args.width or min(im.width for im in imgs)
        scaled = [_fit_into(im, (target_w, int(im.height * target_w / im.width)),
                            "stretch") for im in imgs]
        label_w = (args.label_size or 22) * 8 if args.label else 0
        H = sum(im.height for im in scaled) + gap * (len(scaled) - 1)
        canvas = Image.new("RGBA", (target_w + label_w, H), bg)
        y = 0
        for im, src in zip(scaled, args.input):
            canvas.alpha_composite(to_rgba(im), dest=(0, y))
            if args.label:
                _label(canvas, Path(src).name, (target_w, y), target_w, bg, args)
            y += im.height + gap
    else:  # grid
        cols = args.cols or int(math.ceil(math.sqrt(len(imgs))))
        rows = int(math.ceil(len(imgs) / cols))
        if args.cell:
            cw, ch = parse_size_arg(args.cell, None)
            cell = (cw, ch)
        else:
            cw = args.width or max(im.width for im in imgs)
            ch = args.height or max(im.height for im in imgs)
            cell = (int(cw), int(ch))
        canvas = Image.new("RGBA",
                           (cell[0] * cols + gap * (cols - 1),
                            cell[1] * rows + gap * (rows - 1)), bg)
        for idx, (im, src) in enumerate(zip(imgs, args.input)):
            r, c = divmod(idx, cols)
            fitted = _fit_into(im, cell, args.fit)
            x = c * (cell[0] + gap)
            y = r * (cell[1] + gap)
            canvas.alpha_composite(to_rgba(fitted), dest=(x, y))
            if args.label:
                _label(canvas, Path(src).name, (x, y + cell[1]), cell[0], bg, args)

    dst = Path(args.out) if args.out else Path(args.outdir or Path(args.input[0]).parent) / (
        Path(args.input[0]).stem + "_stitch.png")
    if dst.suffix.lower() not in SAVE_FORMATS:
        dst = dst.with_suffix(".png")
    save_image(canvas, dst, args.quality)
    report({"ok": True, "op": "stitch", "out": str(dst), "mode": args.mode,
            "count": len(imgs), "size": list(canvas.size),
            "bytes": Path(dst).stat().st_size}, args.report)


def _label(canvas, text, xy, span, bg, args):
    size = args.label_size or max(12, int(span * 0.045))
    font = get_font(size, args.font)
    draw = ImageDraw.Draw(canvas, "RGBA")
    draw.text((xy[0] + 6, xy[1] + 4), text, font=font,
              fill=parse_color_arg(args.label_color, (60, 60, 60, 255)))


def cmd_watermark(args):
    img = to_rgba(load_image(args.input))
    W, H = img.size
    if args.image:
        mark = to_rgba(load_image(args.image))
        if args.scale:
            mark = mark.resize((max(1, int(mark.width * args.scale)),
                                max(1, int(mark.height * args.scale))), Image.LANCZOS)
        elif args.width and args.width < mark.width:
            mark = mark.resize((args.width, max(1, int(mark.height * args.width / mark.width))),
                               Image.LANCZOS)
        alpha = mark.split()[-1].point(lambda v: int(v * args.opacity))
        mark.putalpha(alpha)
        if args.rotate:
            mark = mark.rotate(float(args.rotate), expand=True, resample=Image.BICUBIC)
        if args.tile:
            step_x = mark.width + max(40, mark.width // 2)
            step_y = mark.height + max(40, mark.height // 2)
            for y in range(0, H, step_y):
                for x in range(0, W, step_x):
                    img.alpha_composite(mark, dest=(x, y))
        else:
            x, y = parse_point(args.pos, (W, H))
            fx, fy = POS_NAMES.get(str(args.pos).lower(), (0.5, 0.5))
            x = int(x - mark.width * fx - args.margin * (1 if fx else 0))
            y = int(y - mark.height * fy - args.margin * (1 if fy else 0))
            img.alpha_composite(mark, dest=(max(0, x), max(0, y)))
    else:
        if not args.text:
            raise ValueError("水印需要 --text 或 --image")
        size = args.size or max(14, int(min(W, H) * 0.05))
        font = get_font(size, args.font, args.bold)
        layer = Image.new("RGBA", (W, H), (0, 0, 0, 0))
        draw = ImageDraw.Draw(layer, "RGBA")
        tw, th = text_size(draw, args.text, font)
        color = parse_color_arg(args.color, (255, 255, 255, 255))
        color = (color[0], color[1], color[2], int(255 * args.opacity))
        if args.tile:
            step_x = tw + max(60, tw // 2)
            step_y = th + max(60, th // 2)
            for yy in range(0, H + step_y, step_y):
                for xx in range(0, W + step_x, step_x):
                    draw.text((xx, yy), args.text, font=font, fill=color)
            if args.rotate:
                layer = layer.rotate(float(args.rotate), resample=Image.BICUBIC,
                                     center=(W // 2, H // 2))
        else:
            x, y = parse_point(args.pos, (W, H))
            fx, fy = POS_NAMES.get(str(args.pos).lower(), (0.5, 0.5))
            x = int(x - tw * fx - args.margin * (1 if fx else 0))
            y = int(y - th * fy - args.margin * (1 if fy else 0))
            draw.text((max(0, x), max(0, y)), args.text, font=font, fill=color)
            if args.rotate:
                layer = layer.rotate(float(args.rotate), resample=Image.BICUBIC,
                                     center=(max(0, x) + tw // 2, max(0, y) + th // 2))
        img.alpha_composite(layer)
    dst = _out_path(args.input, args.out, args.outdir, suffix="_wm")
    save_image(img, dst, args.quality)
    report({"ok": True, "op": "watermark", "out": str(dst), "tile": bool(args.tile),
            "bytes": Path(dst).stat().st_size}, args.report)


# ----------------------------------------------------------------- PDF

def _parse_pages(spec, total):
    if not spec or spec.lower() == "all":
        return list(range(total))
    pages = []
    for part in str(spec).split(","):
        part = part.strip()
        if not part:
            continue
        if "-" in part:
            a, b = part.split("-", 1)
            a = int(a) if a.strip() else 1
            b = int(b) if b.strip() else total
            pages.extend(range(a, b + 1))
        else:
            pages.append(int(part))
    return [p - 1 for p in pages if 1 <= p <= total]


def cmd_pdf_render(args):
    import pypdfium2 as pdfium
    doc = pdfium.PdfDocument(str(args.input))
    total = len(doc)
    pages = _parse_pages(args.pages, total)
    outdir = Path(args.outdir or Path(args.input).parent)
    outdir.mkdir(parents=True, exist_ok=True)
    made = []
    for i in pages:
        page = doc[i]
        scale = args.dpi / 72.0
        bitmap = page.render(scale=scale)
        img = bitmap.to_pil().convert("RGB")
        dst = outdir / ("%s_p%02d.png" % (Path(args.input).stem, i + 1))
        save_image(img, dst, args.quality)
        made.append({"page": i + 1, "out": str(dst), "size": list(img.size)})
    doc.close()
    report({"ok": True, "op": "pdf-render", "pages": len(made), "total_pages": total,
            "dpi": args.dpi, "results": made}, args.report)


def _image_to_pdf_page(img, writer):
    """把一张 RGBA 图做成一页"带透明通道"的 PDF 页面（供叠加用）。

    直接写 Image XObject + SMask：透明像素真的透明，叠上去不会盖住下层的文字。
    """
    import zlib
    from pypdf import PageObject
    from pypdf.generic import (DecodedStreamObject, DictionaryObject,
                               NameObject, NumberObject)
    w, h = img.size
    rgba = img.convert("RGBA")
    rgb = rgba.convert("RGB")
    alpha = rgba.split()[-1]

    smask = DecodedStreamObject()
    smask.set_data(zlib.compress(alpha.tobytes(), 6))
    smask.update({
        NameObject("/Type"): NameObject("/XObject"),
        NameObject("/Subtype"): NameObject("/Image"),
        NameObject("/Width"): NumberObject(w),
        NameObject("/Height"): NumberObject(h),
        NameObject("/ColorSpace"): NameObject("/DeviceGray"),
        NameObject("/BitsPerComponent"): NumberObject(8),
        NameObject("/Filter"): NameObject("/FlateDecode"),
    })
    smask_ref = writer._add_object(smask)

    xobj = DecodedStreamObject()
    xobj.set_data(zlib.compress(rgb.tobytes(), 6))
    xobj.update({
        NameObject("/Type"): NameObject("/XObject"),
        NameObject("/Subtype"): NameObject("/Image"),
        NameObject("/Width"): NumberObject(w),
        NameObject("/Height"): NumberObject(h),
        NameObject("/ColorSpace"): NameObject("/DeviceRGB"),
        NameObject("/BitsPerComponent"): NumberObject(8),
        NameObject("/Filter"): NameObject("/FlateDecode"),
        NameObject("/SMask"): smask_ref,
    })
    xobj_ref = writer._add_object(xobj)

    page = PageObject.create_blank_page(width=w, height=h)
    page[NameObject("/Resources")] = DictionaryObject({
        NameObject("/XObject"): DictionaryObject({NameObject("/Im0"): xobj_ref})
    })
    content = DecodedStreamObject()
    content.set_data(("q %d 0 0 %d 0 0 cm /Im0 Do Q" % (w, h)).encode("ascii"))
    page[NameObject("/Contents")] = writer._add_object(content)
    return page


def cmd_pdf_overlay(args):
    from pypdf import PdfReader, PdfWriter, Transformation
    reader = PdfReader(str(args.input))
    writer = PdfWriter()
    try:
        writer.pdf_header = "1.5"          # SMask 透明通道需要 1.4+
    except Exception:
        pass
    logo = load_image(args.image) if args.image else None
    for idx, page in enumerate(reader.pages):
        w = float(page.mediabox.width)
        h = float(page.mediabox.height)
        # 归一化区域 x1,y1,x2,y2（0~1，左上原点，自动排序并夹到页面内）
        nx1, ny1, nx2, ny2 = _norm_box(args.box)
        x1, x2 = nx1 * w, nx2 * w
        y_top, y_bottom = (1 - ny1) * h, (1 - ny2) * h
        bw, bh = max(1.0, x2 - x1), max(1.0, y_top - y_bottom)
        layer_img = None
        if logo is not None:
            fitted = _fit_into(to_rgba(logo), (int(bw), int(bh)), args.fit)
            if args.opacity is not None:
                alpha = fitted.split()[-1].point(lambda v: int(v * args.opacity))
                fitted.putalpha(alpha)
            layer_img = fitted
        elif args.text:
            layer_img = Image.new("RGBA", (int(bw), int(bh)), (0, 0, 0, 0))
            d = ImageDraw.Draw(layer_img, "RGBA")
            size = args.size or max(10, int(bh * 0.6))
            txt = args.text
            # 自适应：保证整段文字放得进叠加框（放不下就缩字号，再不行才折行）
            while size > 8:
                font = get_font(size, args.font)
                tw, th = text_size(d, txt, font)
                if tw <= bw - 4 and th <= bh - 4:
                    break
                size -= 1
            font = get_font(size, args.font)
            if text_size(d, txt, font)[0] > bw - 4:
                txt = "\n".join(wrap_text(txt, font, d, int(bw) - 4))
            d.text((2, 2), txt, font=font, anchor="lt",
                   fill=parse_color_arg(args.color, (255, 0, 0, 255)))
        if layer_img is not None:
            lw, lh = layer_img.size
            layer_page = _image_to_pdf_page(layer_img, writer)
            op = Transformation().scale(bw / lw, bh / lh).translate(x1, y_bottom)
            page.merge_transformed_page(layer_page, op, over=True)
        writer.add_page(page)
    dst = Path(args.out) if args.out else Path(args.input).with_name(
        Path(args.input).stem + "_overlay.pdf")
    with open(dst, "wb") as fh:
        writer.write(fh)
    report({"ok": True, "op": "pdf-overlay", "out": str(dst),
            "pages": len(reader.pages), "box": args.box,
            "bytes": Path(dst).stat().st_size}, args.report)


def cmd_pdf_crop(args):
    from pypdf import PdfReader, PdfWriter
    reader = PdfReader(str(args.input))
    writer = PdfWriter()
    pages = _parse_pages(args.pages, len(reader.pages))
    changed = []
    for idx, page in enumerate(reader.pages):
        if idx in pages:
            w = float(page.mediabox.width)
            h = float(page.mediabox.height)
            nx1, ny1, nx2, ny2 = _norm_box(args.box)
            left, right = nx1 * w, nx2 * w
            top, bottom = (1 - ny1) * h, (1 - ny2) * h
            page.mediabox.lower_left = (left, bottom)
            page.mediabox.upper_right = (right, top)
            changed.append(idx + 1)
        writer.add_page(page)
    dst = Path(args.out) if args.out else Path(args.input).with_name(
        Path(args.input).stem + "_crop.pdf")
    with open(dst, "wb") as fh:
        writer.write(fh)
    report({"ok": True, "op": "pdf-crop", "out": str(dst), "pages": changed,
            "bytes": Path(dst).stat().st_size}, args.report)


def cmd_to_pdf(args):
    imgs = []
    for p in args.input:
        im = load_image(p)
        if im.mode in ("RGBA", "LA", "P"):
            im = im.convert("RGBA")
            bg = Image.new("RGB", im.size, (255, 255, 255))
            bg.paste(im, mask=im.split()[-1])
            im = bg
        else:
            im = im.convert("RGB")
        imgs.append(im)
    dst = Path(args.out) if args.out else Path(args.input[0]).with_suffix(".pdf")
    imgs[0].save(str(dst), "PDF", save_all=True, append_images=imgs[1:],
                 resolution=args.dpi)
    report({"ok": True, "op": "to-pdf", "out": str(dst), "pages": len(imgs),
            "bytes": Path(dst).stat().st_size}, args.report)


# ----------------------------------------------------------------- CLI

def build_parser():
    p = argparse.ArgumentParser(prog="imgtool", description="坚祥数字助理 图片基础编辑")
    sub = p.add_subparsers(dest="cmd", required=True)

    def add_common(sp, multi=False):
        sp.add_argument("input", nargs="+" if multi else None, help="输入文件")
        sp.add_argument("--out", help="输出文件路径")
        sp.add_argument("--outdir", help="输出目录")
        sp.add_argument("--quality", type=int, default=92, help="JPEG/WebP 质量，默认 92")
        sp.add_argument("--report", help="把 JSON 结果同时写入该文件")

    sp = sub.add_parser("info", help="查看图片尺寸/格式/透明/EXIF 方向")
    add_common(sp)
    sp.set_defaults(func=cmd_info)

    sp = sub.add_parser("crop", help="裁剪（含按内容自动裁边）")
    add_common(sp)
    sp.add_argument("--box", help="x1,y1,x2,y2（可用百分比，负值从右/下边缘算）")
    sp.add_argument("--aspect", help="只按比例裁（如 16:9、1:1），居中裁")
    sp.add_argument("--gravity", default="center", choices=["center", "top", "bottom", "left", "right"])
    sp.add_argument("--trim", action="store_true",
                    help="按内容自动裁掉四周空白（有透明按透明判，否则按背景色判），忽略 --box")
    sp.add_argument("--margin", type=int, default=0, help="--trim 时四周保留的像素，默认 0")
    sp.add_argument("--tolerance", type=int, default=12, help="--trim 时与背景色的通道差阈值，默认 12")
    sp.add_argument("--background", help="--trim 时的背景色，默认自动取四角")
    sp.set_defaults(func=cmd_crop)

    sp = sub.add_parser("resize", help="缩放（可批量）")
    add_common(sp, multi=True)
    sp.add_argument("--width", type=int)
    sp.add_argument("--height", type=int)
    sp.add_argument("--scale", type=float, help="比例，如 0.5")
    sp.add_argument("--max-side", type=int, help="长边不超过该像素（只缩不放）")
    sp.add_argument("--exact", action="store_true", help="宽高都不保持比例")
    sp.add_argument("--fast", action="store_true",
                    help="批量缩图时走 OpenCV，更快（质量接近）")
    sp.set_defaults(func=cmd_resize)

    sp = sub.add_parser("rotate", help="旋转 / 翻转（可顺带裁掉四角空白）")
    add_common(sp)
    sp.add_argument("--angle", type=float, default=0, help="任意角度，逆时针为正")
    sp.add_argument("--flip", choices=["h", "v"])
    sp.add_argument("--fit", default="expand", choices=["expand", "crop", "clip"],
                    help="expand=扩大画布装下整图（默认）；crop=裁到最大内接矩形（去掉四角空白）；clip=保持原尺寸")
    sp.add_argument("--background", help="转出的空白处颜色，默认透明")
    sp.set_defaults(func=cmd_rotate)

    sp = sub.add_parser("convert", help="格式转换（png/jpg/webp/bmp/tif）")
    add_common(sp, multi=True)
    sp.add_argument("--to", required=True)
    sp.add_argument("--background", help="透明转 JPG 时的底色，默认白")
    sp.set_defaults(func=cmd_convert)

    sp = sub.add_parser("pixelate", help="打马赛克")
    add_common(sp)
    sp.add_argument("--box", required=True)
    sp.add_argument("--blocks", type=int, default=12, help="马赛克格数，越小越糊")
    sp.set_defaults(func=cmd_pixelate)

    sp = sub.add_parser("text", help="加文字")
    add_common(sp)
    sp.add_argument("--text", required=True)
    sp.add_argument("--at", default="c", help="x,y 或位置名 tl/tc/tr/lc/c/rc/bl/bc/br")
    sp.add_argument("--size", type=int)
    sp.add_argument("--color", default="red")
    sp.add_argument("--bg", help="文字底色")
    sp.add_argument("--font")
    sp.add_argument("--bold", action="store_true")
    sp.add_argument("--max-width", type=int, help="超过该宽度自动折行")
    sp.add_argument("--padding", type=int, default=6)
    sp.add_argument("--margin", type=int, default=12)
    sp.add_argument("--outline", help="描边颜色")
    sp.add_argument("--outline-width", type=int, default=0)
    sp.set_defaults(func=cmd_text)

    sp = sub.add_parser("annotate", help="一次画多个元素（矩形/圈/线/箭头/引线/文字/马赛克/SVG/贴图）")
    add_common(sp)
    sp.add_argument("--ops", help="操作清单 JSON 文件")
    sp.add_argument("--json", help="操作清单 JSON 字符串")
    sp.add_argument("--supersample", type=int, default=4,
                    help="几何图元的抗锯齿倍率，默认 4（1=关闭，越大小字细线越平滑但越慢）")
    sp.set_defaults(func=cmd_annotate)

    sp = sub.add_parser("svg", help="叠加 SVG 矢量图层")
    add_common(sp)
    sp.add_argument("--svg", help="SVG 文件")
    sp.add_argument("--svg-text", help="SVG 文本")
    sp.add_argument("--box", help="放置区域 x1,y1,x2,y2，默认整图")
    sp.add_argument("--fit", default="contain", choices=["contain", "cover", "stretch"])
    sp.add_argument("--supersample", type=int, default=3)
    sp.add_argument("--font")
    sp.set_defaults(func=cmd_svg)

    sp = sub.add_parser("lasso", help="多边形套索抠图/裁出选区")
    add_common(sp)
    sp.add_argument("--points", required=True, help='"x,Y x,y ..."')
    sp.add_argument("--feather", type=float, default=0, help="边缘羽化像素")
    sp.add_argument("--invert", action="store_true", help="反选（保留选区外）")
    sp.add_argument("--background", default="transparent", help="换成底色，默认透明")
    sp.add_argument("--bbox", action="store_true", help="按内容裁掉四周空白")
    sp.set_defaults(func=cmd_lasso)

    sp = sub.add_parser("wand", help="魔棒：按颜色相邻扩散选区，可转透明(抠图)/填色/只留选区")
    add_common(sp)
    sp.add_argument("--at", help="种子点：看图后像拿魔棒点一下，如 20,20；多个用空格/分号分隔；"
                                 "不传=从图片四边开始扩散（去背景）")
    sp.add_argument("--color", help="比对用的颜色（默认取种子点自身的颜色），如 '#ffffff'")
    sp.add_argument("--tolerance", type=int, default=32, help="颜色容差 0~255（每通道），默认 32")
    sp.add_argument("--tol", help="分通道容差 r,g,b，如 '20,20,40'（给了就顶掉 --tolerance）")
    sp.add_argument("--range", help='直接给颜色范围 "r1,g1,b1-r2,g2,b2"')
    sp.add_argument("--floating", action="store_true", help="与相邻像素比（渐变底色也能一路扩散）")
    sp.add_argument("--global", dest="global_all", action="store_true",
                    help="不做相邻扩散：整张图里同色的像素全算选中（线稿去白底常用）")
    sp.add_argument("--diagonal", action="store_true", help="8 邻接（默认 4 邻接）")
    sp.add_argument("--no-aa", action="store_true", help="不做边缘抗锯齿（硬边）")
    sp.add_argument("--feather", type=float, default=0, help="选区边缘羽化像素")
    sp.add_argument("--action", default="transparent", choices=["transparent", "fill", "keep"],
                    help="transparent=选区变透明（默认，抠图）；fill=涂成 --fill 色；keep=只留选区")
    sp.add_argument("--fill", default="#ffffff", help="--action fill 时的填充色")
    sp.add_argument("--trim", action="store_true", help="处理完按内容裁掉四周空白")
    sp.add_argument("--margin", type=int, default=8, help="--trim 时保留的像素，默认 8")
    sp.add_argument("--mask-out", help="把选区蒙版另存一张图（检查选得对不对）")
    sp.set_defaults(func=cmd_wand)

    sp = sub.add_parser("stitch", help="多图拼接（横/竖/网格）")
    sp.add_argument("input", nargs="+")
    sp.add_argument("--mode", default="h", choices=["h", "v", "grid"])
    sp.add_argument("--cols", type=int)
    sp.add_argument("--cell", help="网格单元尺寸 宽x高")
    sp.add_argument("--width", type=int)
    sp.add_argument("--height", type=int)
    sp.add_argument("--gap", type=int, default=8)
    sp.add_argument("--background", default="white")
    sp.add_argument("--fit", default="contain", choices=["contain", "cover", "stretch"])
    sp.add_argument("--label", action="store_true", help="每张图下角标文件名")
    sp.add_argument("--label-size", type=int)
    sp.add_argument("--label-color")
    sp.add_argument("--font")
    sp.add_argument("--out")
    sp.add_argument("--outdir")
    sp.add_argument("--quality", type=int, default=92)
    sp.add_argument("--report")
    sp.set_defaults(func=cmd_stitch)

    sp = sub.add_parser("watermark", help="加水印（文字或图片，可平铺/旋转）")
    add_common(sp)
    sp.add_argument("--text")
    sp.add_argument("--image")
    sp.add_argument("--pos", default="br")
    sp.add_argument("--size", type=int)
    sp.add_argument("--color", default="#ffffff")
    sp.add_argument("--opacity", type=float, default=0.35)
    sp.add_argument("--scale", type=float)
    sp.add_argument("--width", type=int)
    sp.add_argument("--rotate", type=float, default=0)
    sp.add_argument("--tile", action="store_true")
    sp.add_argument("--margin", type=int, default=12)
    sp.add_argument("--font")
    sp.add_argument("--bold", action="store_true")
    sp.set_defaults(func=cmd_watermark)

    sp = sub.add_parser("pdf-render", help="PDF 页面渲染成 PNG（再当图片编辑）")
    add_common(sp)
    sp.add_argument("--pages", default="all", help="如 1,3-5，默认 all")
    sp.add_argument("--dpi", type=int, default=150)
    sp.set_defaults(func=cmd_pdf_render)

    sp = sub.add_parser("pdf-overlay", help="PDF 每页叠加图片或文字图层（真图层，可选中）")
    add_common(sp)
    sp.add_argument("--image", help="要叠加的图片（如 logo、印章）")
    sp.add_argument("--text", help="要叠加的文字（与 --image 二选一）")
    sp.add_argument("--box", required=True, help="归一化区域 x1,y1,x2,y2（0~1，左上原点）")
    sp.add_argument("--fit", default="contain", choices=["contain", "cover", "stretch"])
    sp.add_argument("--opacity", type=float)
    sp.add_argument("--size", type=int)
    sp.add_argument("--color", default="red")
    sp.add_argument("--font")
    sp.set_defaults(func=cmd_pdf_overlay)

    sp = sub.add_parser("pdf-crop", help="裁切 PDF 页面（改页面可视区域）")
    add_common(sp)
    sp.add_argument("--box", required=True, help="归一化区域 x1,y1,x2,y2（0~1，左上原点）")
    sp.add_argument("--pages", default="all")
    sp.set_defaults(func=cmd_pdf_crop)

    sp = sub.add_parser("to-pdf", help="多张图片合成一个 PDF")
    add_common(sp, multi=True)
    sp.add_argument("--dpi", type=int, default=150)
    sp.set_defaults(func=cmd_to_pdf)

    return p


def main(argv=None):
    parser = build_parser()
    args = parser.parse_args(argv)
    if not hasattr(args, "func"):
        parser.error("缺少子命令")
    inputs = args.input if isinstance(args.input, list) else [args.input]
    for src in inputs:
        if not Path(src).is_file():
            parser.error("找不到输入文件：%s" % src)
    try:
        args.func(args)
    except Exception as exc:      # 统一成可读错误
        sys.stderr.write("ERROR: %s\n" % exc)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
