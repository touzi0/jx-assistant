---
name: image-edit
displayName: 图片基础编辑
description: 对图片做基础加工（不改内容、不做 AI 生成）：裁剪/自动裁白边、缩放、旋转转正、格式转换、马赛克、红框箭头、文字与引线标注、SVG 叠层、套索/魔棒抠图去背景、拼图、水印；PDF 可渲染成图、裁页、盖章加水印。说「裁一下/压小/打码/圈出来/去白底变透明/拼成一张/盖个章」就用它。
version: 1.1.0
---

# 图片基础编辑

一条命令做一件事，结果都是文件（默认**不覆盖原文件**，输出为 `<原名>_edit.<ext>`）。
全部基于随软件分发的便携 Python 运行时（Pillow / numpy / OpenCV / pypdf / pypdfium2），
**客户电脑零安装**。

- 脚本：`<技能目录>\scripts\imgtool.py`，SVG 渲染器：`<技能目录>\scripts\svg_render.py`
- 技能目录：`<安装目录>\技能\image-edit`（内置技能，随安装包分发；用户技能才在 `技能\user\<id>\`）
- 解释器：`<安装目录>\技能\_runtime\python\python.exe`（Windows）/ `<安装目录>/技能/_runtime/python/bin/python3`（Linux/macOS）
- 调用后标准输出是 JSON（`{"ok":true,"out":"...","size":[宽,高],...}`），出错时退出码 2、stderr 给一句中文原因

## 何时用（触发场景）

| 用户说法 | 用哪条命令 |
| --- | --- |
| 裁掉四周/裁成 1:1/只要中间那块 | `crop` |
| 裁掉四周白边/多余边框 | `crop --trim --margin 8` |
| 图片太大、压小一点、长边不超过 1600 | `resize`（大批量加 `--fast`） |
| 转成 PNG/JPG/WebP、JPG 转 PNG | `convert` |
| 手机拍的图方向反了 | `rotate`（`info` 先看 EXIF 方向；读取时已自动纠正） |
| 照片歪了，转正再裁齐 | `rotate --angle 1.5 --fit crop` |
| 把身份证号/手机号/名字打码 | `pixelate`（或 `annotate` 里的 `pixelate`） |
| 圈出问题、加红框、画箭头、涂鸦 | `annotate` / `svg` |
| 图上写一行字、加标注 | `text`（或 `annotate` 的 `text`/`leader`） |
| 从文字拉一条引线指向某处 | `annotate` 的 `leader` 操作 |
| 把这几张图拼成一张/长图/九宫格 | `stitch` |
| 抠出这个人/这块区域 | `lasso`（多边形套索） |
| 去掉白底/纯色底，变成透明 PNG；抠掉背景 | `wand`（魔棒） |
| 只留下某块颜色区域，其余全透明 | `wand --action keep` |
| 加水印（文字或 logo，可平铺） | `watermark` |
| 图片转 PDF、多张合一个 PDF | `to-pdf` |
| PDF 盖章/加 logo/加水印/改内容 | `pdf-overlay`（真图层，文字可选中） |
| PDF 页面裁掉页眉页脚/白边 | `pdf-crop` |
| 把 PDF 当图片改（画圈、打码） | `pdf-render` → 图片命令 → `to-pdf` |

### 边界（不做什么）

不用它：AI 生成/文生图、人像美颜、发丝级精细抠图；图片里的文字识别用 `ocr` 技能；
读 PDF 里的文字用 `pdf` 技能（本技能只把 PDF 当画布）。

## 命令速查

```bash
PY="<安装目录>/技能/_runtime/python/python.exe"      # Linux/mac 换成 python3 路径
T="<安装目录>/技能/image-edit/scripts/imgtool.py"

python "$T" info    a.jpg                                  # 先侦察：尺寸/格式/透明/EXIF
python "$T" crop    a.jpg --box 100,100,600,400            # 也可 10%,10%,-10%,-10%（负值从右/下算）
python "$T" crop    a.jpg --aspect 1:1                     # 只按比例居中裁（16:9、4:3…）
python "$T" crop    a.jpg --trim --margin 8                # 按内容自动裁掉四周空白/同色边
python "$T" resize  a.jpg --max-side 1600                  # 长边限制（只缩不放）
python "$T" resize  a.jpg --scale 0.5                      # 或 --width 800 / --height 600 / --exact
python "$T" resize  *.jpg --max-side 1600 --outdir small --fast   # 批量 + OpenCV 加速
python "$T" rotate  a.jpg --angle 90                       # 或 --flip h|v
python "$T" rotate  a.jpg --angle 1.5 --fit crop           # 转正并裁掉四角空白（原比例最大内接）
python "$T" wand    a.png --trim --margin 8                # 魔棒去背景：四边主色扩散 → 透明 PNG
python "$T" wand    a.png --at 20,20 --tolerance 24        # 从指定点扩散（像拿魔棒点一下）
python "$T" wand    a.png --global --tolerance 20          # 整图同色全去掉（线稿去白底最干净）
python "$T" wand    a.png --at 20,20 --action fill --fill '#ffff00'   # 选区涂色
python "$T" wand    a.png --at 600,300 --action keep       # 只留选区，其余透明
python "$T" convert a.jpg --to png                         # jpg/png/webp/bmp/tif
python "$T" pixelate a.jpg --box 200,200,400,300 --blocks 12
python "$T" text    a.jpg --text "注意：这里破损" --at br --size 40 --color red
python "$T" text    a.jpg --text "很长的一段说明" --at tl --max-width 300 --bg '#ffff00'
python "$T" svg     a.jpg --svg draw.svg --box 0,0,100%,100%      # 叠加矢量图层
python "$T" annotate a.jpg --ops ops.json                  # 一次画多个元素（见下）
python "$T" lasso   a.jpg --points "700,150 1000,150 1000,450 700,450" [--feather 4] [--background white] [--bbox]
python "$T" stitch  a.jpg b.jpg c.jpg --mode grid --cols 2 --cell 400x300 --gap 8 --label
python "$T" stitch  *.jpg --mode v --width 1080            # 竖着拼成长图（等宽）
python "$T" watermark a.jpg --text "内部资料 禁止外传" --pos br --opacity 0.35
python "$T" watermark a.jpg --image logo.png --pos tr --scale 0.3
python "$T" watermark a.jpg --text "样张" --tile --rotate 30 --opacity 0.2
python "$T" pdf-render  doc.pdf --pages 1-3 --dpi 150 --outdir pages
python "$T" pdf-overlay doc.pdf --image seal.png --box 0.6,0.05,0.95,0.25   # 盖章/logo
python "$T" pdf-overlay doc.pdf --text "内部文件 禁止外传" --box 0.2,0.45,0.8,0.1 --size 40
python "$T" pdf-crop    doc.pdf --box 0.05,0.1,0.95,0.85 --pages all
python "$T" to-pdf  a.jpg b.jpg --out 相册.pdf
```

### 抠图：三种做法怎么选

| 场景 | 做法 |
| --- | --- |
| 底是白/纯色，要去掉变成透明 PNG | `wand` 不给 `--at`（四边主色扩散），或 `--global`（整图同色都去，线稿最干净） |
| 底色不均匀/有渐变，或只想抠某一块 | `wand --at x,y`：**先看图，把种子点落在要去掉的区域里**（像拿魔棒点一下），多个区域用空格分隔多个点 |
| 主体和背景颜色接近、只能靠轮廓 | `lasso --points "..."`（按坐标圈多边形） |

`wand` 的关键参数：`--tolerance`（每通道容差，先 20~32 试，去不干净就加大）、
`--tol r,g,b`（分通道）、`--range "r1,g1,b1-r2,g2,b2"`（直接给颜色范围）、
`--floating`（与相邻像素比，渐变底一路扩散）。结果 `--trim` 可顺手裁边；
`--mask-out 文件` 存选区蒙版，方便确认选得对不对。输出默认 PNG（带透明）。

### annotate 的 ops（一次画多个元素）

`--ops ops.json`（推荐，避免命令行引号问题）或 `--json '<数组>'`。坐标一律"左上为原点"，
可以是像素 `[100, 200]`，也可以是百分比字符串 `"50%"`，区域还可以用负值从右边/下边算。

```json
[
  {"op": "rect",     "box": [100, 100, 500, 300], "color": "red", "width": 6},
  {"op": "rect",     "box": "10%,10%,90%,90%", "fill": "#ff000033"},
  {"op": "rect",     "box": [100, 100, 500, 300], "color": "red", "width": 6, "opacity": 0.35},
  {"op": "circle",   "center": [850, 300], "radius": 120, "color": "#ff0000", "width": 6},
  {"op": "ellipse",  "box": [600, 200, 900, 400], "color": "blue", "width": 4},
  {"op": "arrow",    "points": [[520, 200], [720, 200]], "color": "blue", "width": 5},
  {"op": "line",     "points": [[900, 600], [1000, 560], [1100, 660]], "color": "orange", "width": 7,
   "blend": "multiply"},
  {"op": "leader",   "points": [[1120, 812], [690, 710]], "color": "#999999", "width": 2,
   "text": "喉咙入口", "text_size": 26, "dot": 4, "blend": "multiply"},
  {"op": "polygon",  "points": [[60, 620], [200, 560], [220, 700]], "fill": "#00ff0055", "color": "#008000"},
  {"op": "pixelate", "box": [120, 120, 480, 280], "blocks": 6},
  {"op": "blur",     "box": [120, 120, 480, 280], "radius": 12},
  {"op": "text",     "text": "圈选区域", "at": [700, 130], "size": 36, "color": "red", "bg": "#ffff00"},
  {"op": "svg",      "file": "draw.svg", "box": [0, 0, "100%", "100%"]},
  {"op": "image",    "image": "logo.png", "at": [20, 20], "scale": 0.4, "opacity": 0.8}
]
```

- 几何图元（rect/circle/ellipse/line/arrow/polygon/leader）默认走 4 倍超采样，**斜线圆框都是抗锯齿的**；
  想更快或要硬边加 `--supersample 1`。
- `opacity`（0~1）控制不透明度；`blend` 可选 `normal`（默认）/`multiply`/`screen`/`darken`/`lighten`
  ——往线稿上加浅色标注用 `multiply` 最自然（不会盖成一块实心）。
- `leader`（标注引线）＝文字 + 一条从起点拉到终点的线，文字自动放在起点远离终点的一侧；
  `dot` 在终点画圆点（0 不画），`gap` 控制文字与线头的间距。
- 颜色里带透明度（`#ff000080`）与 `opacity` 会相乘。

### SVG 图层（"像画图那样"圈重点）

模型可直接生成 SVG 文本交给 `--svg-text`，或写成文件给 `--svg`。支持
`path`（M/L/H/V/C/S/Q/T/A/Z，含相对命令与曲线）、`rect/circle/ellipse/line/polyline/polygon/g/text`、
`transform(translate/scale/rotate/matrix)`、`fill/stroke/stroke-width/opacity`、内联 `style`。
不支持渐变、滤镜、clipPath、CSS 类。

```xml
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 300">
  <rect x="10" y="10" width="380" height="280" fill="none" stroke="#ff0000" stroke-width="8"/>
  <circle cx="120" cy="150" r="70" fill="none" stroke="#ff0000" stroke-width="8"/>
  <path d="M260 90 C 320 40, 360 200, 300 250" stroke="#0000ff" stroke-width="10" fill="none"/>
</svg>
```

## 做完之后

1. 结果文件用 `deliver_result` 登记交付（用户界面才有下载卡片）；
2. 输出目录/文件名要在回复里说清楚，别只说"已处理"；
3. 批量任务在回复里给一行汇总（几张、多大、存哪）。

## 坑（踩过的，照着绕）

1. **默认不覆盖原文件**：输出 `<原名>_edit.<ext>`；确需覆盖用 `--out` 指定原路径（原文件会被替换）。
2. **透明转 JPG 会变黑/花**：`convert`/`save` 已自动合白底，要别的底色用 `--background '#f0f0f0'`。
3. **中文路径**：本脚本全程走 Pillow 读写，中文路径没问题；但**OpenCV 的 `cv2.imread/imwrite` 遇中文路径会静默失败**（返回 None/False 不报错）——只有 `resize --fast` 用了 OpenCV，它走的是 numpy 数组 + Pillow 落盘，安全。
4. **中文字体**：自动探测（Windows 微软雅黑 / Linux Noto CJK / macOS PingFang），Linux 上若没装中文字体要自带或指定 `--font`。
5. **EXIF 方向**：读取时已 `exif_transpose` 自动摆正，`info` 可查看原始方向标记。
6. **PDF 叠加是"真图层"**：透明像素真的透明，不会盖住下面的字；叠加层是位图，PDF 体积会涨几十 KB/页。`--box` 用 0~1 的比例（左上原点，如 `0.6,0.05,0.95,0.25`），程序会自动排序并夹到页面内。文字水印的字号会自动缩到框内——**框给大一点，字才大**；图片（章/logo）默认等比放进框内（`--fit cover` 可裁满框）。
7. **PDF 页面渲染会丢文字层**：`pdf-render` → 编辑 → `to-pdf` 这条路产出的是图片型 PDF（不能再搜文字），只在必须"画圈打码"时用；盖章/水印请用 `pdf-overlay`。
8. **拼接对齐规则**：横向按"最小高度"、纵向按"最小宽度"等比对齐（不放大、不裁切），需要固定尺寸用 `--width`/`--height`/`--cell`。
9. **命令行的 `%` 和引号**：复杂 ops 一律写 JSON 文件用 `--ops`；命令行里的 `"10%"` 记得带引号。
10. **裁剪坐标越界**：程序会夹到画布内并在区域为空时报错（退出码 2），不会静默出空图。
11. **魔棒要"看图点种子"**：`--at` 的坐标要落在**想去掉的区域里**（落在线条上会只选中那根线）。图里被线条围住的白块（比如脸、被头发隔开的空隙）连不通，要再给一个种子点，或者用 `--global` 整图同色。
12. **魔棒结果带透明**：存成 `.jpg/.bmp` 会被合白底（看着像没抠掉），一律存 `.png`（默认就是）。
13. **边界有锯齿/毛边**：`wand` 默认在容差边界做半透明过渡；仍不满意就调 `--feather 1~2` 或换 `--floating`。反过来，如果发现线条被啃掉，说明 `--tolerance` 太大。
14. **`rotate --fit crop` 会缩小画布**：它裁到"原比例的最大内接矩形"，所以 20° 转正后 400×200 会变成 246×123（这是数学结果，不是 bug）；想保持原尺寸用 `--fit clip`（四角内容会被切掉），想全留用 `--fit expand`（四角是空白）。
15. **`crop --trim` 的背景判定**：有透明通道按 alpha 判；普通照片按"四角主色"判，背景不是纯色时可能裁不干净——用 `--background '#f0f0f0'` 指定底色，或调大 `--tolerance`。
16. **macOS 运行时暂缺 OpenCV**：`wand`（魔棒）与 `resize --fast` 依赖 cv2，Windows / Linux 运行时基线都带，macOS 的还没装——在 macOS 上这两条命令会报「魔棒需要 OpenCV」，其余命令照常可用。

## 分发形态（内置技能）

本技能是**内置技能**：随安装包与静默更新（skills 块）分发，客户零安装、常开不可删；
目录在 `<安装目录>\技能\image-edit\`。用户技能才放 `技能\user\<id>\`。
依赖 cv2 在 Windows / Linux 运行时基线里，macOS 暂缺（见坑 16）。

维护时改完本目录，三处名单要同步（漏一处：出包自检失败，或热更整块被客户端拒收；第三行 `打包\发布静默更新.ps1` 是 Windows 侧打包流程的名单）：

| 位置 | 内容 |
| --- | --- |
| `skills.go` | `//go:embed 技能/...` 内嵌白名单（漏了 `TestEmbeddedSkillsTreeIsWhitelistOnly` 直接失败） |
| `skill_manager.go` | `builtinSkillOrder`（设置页展示顺序、热更白名单、user/ 旧副本迁移共用） |
| `打包\发布静默更新.ps1` | `$builtin` 列表（发 skills 块用） |

出包/发新版前删掉 `scripts\__pycache__\`（跑过脚本就会生成，换台机器没用还变大；macOS 上等价命令 `rm -rf <安装目录>/技能/image-edit/scripts/__pycache__`）：

```powershell
Remove-Item "<安装目录>\技能\image-edit\scripts\__pycache__" -Recurse -Force -ErrorAction SilentlyContinue
```
