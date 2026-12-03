package com.jianxiang.link

import android.content.Context
import android.net.Uri
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale

/**
 * 手机壳自己的「下载管理」库（首页 → 下载管理）。
 *
 * 为什么要有它：电脑端交付卡的「下载」在网页里是 `blob:` + `a[download]` 那套
 * （远程模式经隧道取 blob 再触发保存）。浏览器里没问题，**WebView 不支持 blob 下载**
 * ——DownloadListener 拿到的是 `blob:https://…` 这种地址，下载器根本取不到内容，
 * 于是手机壳里点交付卡的下载就报"下载失败"（2026-10-27 用户实测）。
 *
 * 现在改成：网页侧把字节（base64 分块）交给壳，壳落到自己的私有目录
 * `files/downloads/`，首页「下载管理」里列出、可打开/分享/删除。这样不依赖
 * 系统 DownloadManager（它也没有 blob 通路），也不需要任何存储权限。
 *
 * 落盘文件名就是原始文件名（2026-12-03）：此前文件按 "<时间戳>-<随机数>.<扩展名>"
 * 落盘、中文名只记在索引里做展示——分享出去的 content:// 对方只看得到那串数字，
 * 用户实测「分享出去文件名全变了」。现在网页交来的名字在 begin 时就清洗成合法
 * 文件名（非法字符换 _、按字节截断保扩展名、重名顺延 (1)）并以它落盘；索引里
 * `file` 记落盘名、`name` 是展示名（新条目两者相同——列表里看到的就是分享出去
 * 的名字）。老条目（`file` 为空＝落盘名就是 id）首次读到时顺手改成真名。
 *
 * 索引存在 `files/downloads/index.json`；进行中的下载只在内存里持有流，先写
 * `<文件名>.part`、finish 时改成正式名（分块由同一次 JS 调用链顺序 append，壳被
 * 杀就作废，留下的 .part 在下次 list 时清掉）。
 */
object DownloadStore {

    data class Item(
        val id: String,
        val name: String,   // 展示名；新条目＝落盘文件名
        val file: String,   // 落盘文件名；老条目为空＝落盘名就是 id
        val mime: String,
        val size: Long,
        val at: Long,
    ) {
        fun sizeText(): String = when {
            size >= 1024L * 1024 -> String.format(Locale.US, "%.1f MB", size / 1048576.0)
            size >= 1024L -> String.format(Locale.US, "%.0f KB", size / 1024.0)
            else -> "$size B"
        }

        fun timeText(): String =
            SimpleDateFormat("MM-dd HH:mm", Locale.getDefault()).format(Date(at))
    }

    private const val DIR = "downloads"
    private const val INDEX = "index.json"
    private const val PART = ".part"
    private const val FALLBACK = "下载文件"

    /** 落盘名字节上限：Linux 单段文件名上限 255 字节（超了直接建不了文件），留出
     *  "(N)" 与 ".part" 的余量；按字节算——中文一个字 3 字节 */
    private const val MAX_NAME_BYTES = 200

    /** 进行中的下载（只在内存，见文件头说明） */
    private class Open(val os: FileOutputStream, val file: File, val mime: String)
    private val open = HashMap<String, Open>()
    private val lock = Any()

    fun dir(ctx: Context): File = File(ctx.filesDir, DIR).apply { mkdirs() }

    private fun indexFile(ctx: Context) = File(dir(ctx), INDEX)

    private fun partOf(f: File) = File(f.parentFile, f.name + PART)

    /** 索引里的 id 与落盘名都是本库生成的，不含路径分隔符；索引在私有目录也只有
     *  我们写——这里仍挡一层路径穿越：带分隔符或只是 "." / ".." 的条目直接不认 */
    private fun plainName(s: String): Boolean =
        s.isNotEmpty() && s != "." && s != ".." && !s.contains('/') && !s.contains('\\')

    private fun fileOf(ctx: Context, item: Item): File = File(dir(ctx), item.file.ifEmpty { item.id })

    /** 整段在锁里：读索引 → 老条目改名 → 回写是一个整体，桥线程（finish/openDownload）
     *  与界面线程（首页计数、下载列表）同时调时不至于一个按旧索引回写、把刚改名的
     *  条目丢掉。索引很小，持锁代价可忽略。 */
    fun list(ctx: Context): List<Item> = synchronized(lock) {
        sweepOrphanParts(ctx)
        val f = indexFile(ctx)
        if (!f.exists()) return@synchronized emptyList()
        try {
            val arr = JSONArray(f.readText(Charsets.UTF_8))
            val items = ArrayList<Item>()
            for (i in 0 until arr.length()) {
                val o = arr.optJSONObject(i) ?: continue
                val id = o.optString("id")
                val file = o.optString("file", "")
                if (!plainName(id) || (file.isNotEmpty() && !plainName(file))) continue
                val it = Item(
                    id = id,
                    name = o.optString("name", id),
                    file = file,
                    mime = o.optString("mime", ""),
                    size = o.optLong("size", 0L),
                    at = o.optLong("at", 0L),
                )
                if (fileOf(ctx, it).exists()) items.add(it) // 文件被外部清掉的不再列出
            }
            if (renameLegacy(ctx, items)) writeIndex(ctx, items)
            items.sortedByDescending { it.at }
        } catch (e: Exception) {
            emptyList()
        }
    }

    private fun writeIndex(ctx: Context, items: List<Item>) {
        val arr = JSONArray()
        for (it in items) {
            arr.put(
                JSONObject()
                    .put("id", it.id)
                    .put("name", it.name)
                    .put("file", it.file)
                    .put("mime", it.mime)
                    .put("size", it.size)
                    .put("at", it.at),
            )
        }
        val f = indexFile(ctx)
        val tmp = File(dir(ctx), "$INDEX.tmp")
        tmp.writeText(arr.toString(), Charsets.UTF_8)
        if (f.exists()) f.delete()
        tmp.renameTo(f)
    }

    /** 老条目（2026-12-03 前落盘名就是 id）改成以展示名落盘——分享出去才是中文名。
     *  改名成功才回写索引，失败的下次再试。返回是否有改动。调用方持有 lock。 */
    private fun renameLegacy(ctx: Context, items: MutableList<Item>): Boolean {
        var changed = false
        val taken = HashSet<String>()
        items.forEach { if (it.file.isNotEmpty()) taken.add(it.file) }
        open.values.forEach { taken.add(it.file.name) }
        for (i in items.indices) {
            val it = items[i]
            if (it.file.isNotEmpty()) continue
            val want = withExt(sanitize(it.name).ifEmpty { FALLBACK }, extOf(it.id) ?: "")
            val target = uniqueFile(dir(ctx), want, taken)
            if (File(dir(ctx), it.id).renameTo(target)) {
                items[i] = it.copy(name = target.name, file = target.name)
                taken.add(target.name)
                changed = true
            }
        }
        return changed
    }

    /** 清掉上个进程留下的半截文件（本次进程里正在写的在 open 里，不动） */
    private fun sweepOrphanParts(ctx: Context) {
        val live = open.values.map { it.file.name }.toSet()
        dir(ctx).listFiles()?.forEach {
            if (it.name.endsWith(PART) && it.name.removeSuffix(PART) !in live) it.delete()
        }
    }

    /** 开始一个下载：返回 id（失败返回 null）。name 是网页交来的原始文件名（交付卡的
     *  basename），清洗后直接当落盘文件名；mime 只在名字没扩展名时用来补扩展名。 */
    fun begin(ctx: Context, name: String?, mime: String?): String? {
        val m = mime ?: ""
        val base = sanitize(name).ifEmpty { FALLBACK }
        val want = withExt(base, extOf(base) ?: extOfMime(m))
        val id = System.currentTimeMillis().toString() + "-" + (1000..9999).random()
        return try {
            synchronized(lock) {
                val target = uniqueFile(dir(ctx), want, open.values.map { it.file.name }.toSet())
                val os = FileOutputStream(partOf(target))
                open[id] = Open(os, target, m)
            }
            id
        } catch (e: Exception) {
            android.util.Log.d("JxLink", "download begin fail: ${e.message}")
            null
        }
    }

    /** 追加一块（base64）。返回 false 表示这块写失败（下载会判失败）。 */
    fun append(id: String?, base64: String?): Boolean {
        if (id == null || base64 == null) return false
        return try {
            val bytes = android.util.Base64.decode(base64, android.util.Base64.DEFAULT)
            synchronized(lock) {
                val o = open[id] ?: return false
                o.os.write(bytes)
            }
            true
        } catch (e: Exception) {
            android.util.Log.d("JxLink", "download append fail: ${e.message}")
            false
        }
    }

    /** 收尾：关流、.part 改成正式名、按实际大小写索引。返回落成的条目（失败 null）。 */
    fun finish(ctx: Context, id: String?): Item? {
        if (id == null) return null
        val o = synchronized(lock) { open.remove(id) } ?: return null
        try {
            o.os.flush()
            o.os.close()
        } catch (e: Exception) {
            android.util.Log.d("JxLink", "download finish fail: ${e.message}")
            partOf(o.file).delete()
            return null
        }
        val f = o.file
        if (!partOf(f).renameTo(f) || !f.exists()) {
            partOf(f).delete()
            return null
        }
        val item = Item(
            id = id,
            name = f.name,
            file = f.name,
            mime = o.mime,
            size = f.length(),
            at = System.currentTimeMillis(),
        )
        synchronized(lock) { writeIndex(ctx, list(ctx).filter { it.id != id } + item) }
        return item
    }

    fun abort(id: String?) {
        if (id == null) return
        val o = synchronized(lock) { open.remove(id) } ?: return
        try {
            o.os.close()
        } catch (e: Exception) {
        }
        partOf(o.file).delete()
    }

    fun delete(ctx: Context, id: String): Boolean {
        abort(id)
        return synchronized(lock) {
            val items = list(ctx)
            val ok = items.find { it.id == id }?.let { fileOf(ctx, it).delete() } ?: false
            writeIndex(ctx, items.filter { it.id != id })
            ok
        }
    }

    fun clear(ctx: Context) {
        synchronized(lock) {
            for (o in open.values) try { o.os.close() } catch (e: Exception) {}
            open.clear()
            dir(ctx).listFiles()?.forEach { if (it.name != INDEX) it.delete() }
            writeIndex(ctx, emptyList())
        }
    }

    fun uriFor(ctx: Context, item: Item): Uri =
        androidx.core.content.FileProvider.getUriForFile(
            ctx, ctx.packageName + ".fileprovider", fileOf(ctx, item),
        )

    /* ---------- 文件名与类型 ---------- */

    /** 网页交来的名字 → 合法落盘名：
     *  - 分隔符、控制字符与 Windows 非法字符 `/ \ : * ? " < > |` 换成 `_`（Android 本身
     *    只禁 `/` 和 NUL，但文件多半会再分享到微信/电脑那边，按最严的一套来）；
     *  - 去掉开头的点（点开头在文件管理器里是隐藏文件）与结尾的点、空格；
     *  - 按字节截断到 MAX_NAME_BYTES、扩展名保留——中文一个字 3 字节，按字符截 120
     *    个字会超 Linux 的 255 字节上限，直接建不了文件；
     *  - 清完为空（空名 / 纯点）由调用方兜底。
     *  纯函数，JVM 单测直接覆盖（DownloadStoreNameTest）。 */
    internal fun sanitize(name: String?): String {
        var n = (name ?: "").trim()
            .replace('/', '_')
            .replace('\\', '_')
            .replace(Regex("[\\u0000-\\u001f\\u007f:*?\"<>|]"), "_")
            .trimStart('.')
            .trimEnd('.', ' ')
        val ext = extOf(n)?.let { ".$it" } ?: ""
        if (n.toByteArray(Charsets.UTF_8).size > MAX_NAME_BYTES) {
            val base = if (ext.isEmpty()) n else n.dropLast(ext.length)
            n = fitBytes(base, MAX_NAME_BYTES - ext.toByteArray(Charsets.UTF_8).size)
                .trimEnd('.', ' ') + ext
        }
        return n
    }

    /** 取前 maxBytes 字节的 UTF-8 前缀（按码点切，不劈开代理对） */
    private fun fitBytes(s: String, maxBytes: Int): String {
        val sb = StringBuilder()
        var used = 0
        var i = 0
        while (i < s.length) {
            val cp = s.codePointAt(i)
            used += if (cp < 0x80) 1 else if (cp < 0x800) 2 else if (cp < 0x10000) 3 else 4
            if (used > maxBytes) break
            sb.appendCodePoint(cp)
            i += Character.charCount(cp)
        }
        return sb.toString()
    }

    /** 名字没有扩展名时补一个（有就不动） */
    private fun withExt(name: String, ext: String): String =
        if (ext.isEmpty() || extOf(name) != null) name else "$name.$ext"

    /** 重名按「名字(1).ext」顺延：既看磁盘上已有的，也看正在下载的（它们此刻还是
     *  .part，磁盘上没有正式名——不算进来，两次下载同名会撞成同一个文件） */
    internal fun uniqueFile(d: File, name: String, taken: Set<String>): File {
        if (name !in taken && !File(d, name).exists()) return File(d, name)
        val dot = name.lastIndexOf('.')
        val base = if (dot > 0) name.substring(0, dot) else name
        val ext = if (dot > 0) name.substring(dot) else ""
        for (i in 1..9999) {
            val cand = "$base($i)$ext"
            if (cand !in taken && !File(d, cand).exists()) return File(d, cand)
        }
        return File(d, "$base-${System.currentTimeMillis()}$ext")
    }

    private fun extOf(name: String?): String? {
        val n = name ?: return null
        val i = n.lastIndexOf('.')
        if (i <= 0 || i == n.length - 1) return null
        val e = n.substring(i + 1).lowercase()
        return if (e.length in 1..5 && e.all { it.isLetterOrDigit() }) e else null
    }

    private fun extOfMime(mime: String?): String {
        val m = (mime ?: "").substringBefore(';').trim().lowercase()
        return when (m) {
            "application/pdf" -> "pdf"
            "application/zip" -> "zip"
            "text/plain" -> "txt"
            "text/csv" -> "csv"
            "text/markdown" -> "md"
            "application/json" -> "json"
            "application/msword" -> "doc"
            "application/vnd.openxmlformats-officedocument.wordprocessingml.document" -> "docx"
            "application/vnd.ms-excel" -> "xls"
            "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" -> "xlsx"
            "application/vnd.ms-powerpoint" -> "ppt"
            "application/vnd.openxmlformats-officedocument.presentationml.presentation" -> "pptx"
            "image/png" -> "png"
            "image/jpeg" -> "jpg"
            "image/gif" -> "gif"
            "audio/mpeg" -> "mp3"
            "video/mp4" -> "mp4"
            else -> ""
        }
    }

    /* ---------- 直链下载（DownloadListener → 系统 DownloadManager）的命名 ---------- */

    private val CD_FILENAME_STAR =
        Regex("filename\\*\\s*=\\s*(?:\"([^\"]*)\"|([^;\\s]+))", RegexOption.IGNORE_CASE)
    private val CD_FILENAME =
        Regex("filename\\s*=\\s*(?:\"([^\"]*)\"|([^;\\s]+))", RegexOption.IGNORE_CASE)

    /**
     * 直链下载的落盘名（WebView 里直接导航到一个附件地址时走这条，落公共 Downloads）。
     * 服务端下载接口给的是 RFC 5987 的 `filename*=UTF-8''%E6%8A%A5…`，而系统
     * `URLUtil.guessFileName` 不解码——会把 "UTF-8''%E6%8A%A5…" 整串当文件名；所以
     * 这里自己认 Content-Disposition（filename* 优先，其次 filename=），退而取 URL
     * 末段，最后按 mime 补扩展名；再过一遍 sanitize——系统下载器不替我们兜非法字符。
     */
    fun nameFromResponse(url: String?, contentDisposition: String?, mime: String?): String {
        val raw = contentDisposition?.let { dispositionName(it) }
            ?: url?.let { android.webkit.URLUtil.guessFileName(it, null, mime) }
            ?: FALLBACK
        val base = sanitize(raw).ifEmpty { FALLBACK }
        return withExt(base, extOf(base) ?: extOfMime(mime))
    }

    /** Content-Disposition 里的文件名：`filename*=UTF-8''<百分号编码>`（RFC 5987）优先，
     *  其次 `filename="…"` / `filename=…`（原样取）；都没有返回 null */
    private fun dispositionName(header: String): String? {
        // 值整体带引号（filename*="UTF-8''…"，RFC 6266 允许）、或只给编码部分带引号的写法
        // 都有：引号本身不属于文件名（文件名里的引号只会以 %22 出现），一律去掉
        fun token(re: Regex): String? =
            re.find(header)?.let { it.groupValues[1].ifEmpty { it.groupValues[2] } }?.replace("\"", "")
        val star = token(CD_FILENAME_STAR)
        if (star != null) {
            // 格式 charset'lang'percent-encoded；只认 UTF-8（服务端只发这个），不合规就退到 filename=
            val parts = star.split("'", limit = 3)
            if (parts.size == 3 && parts[0].equals("utf-8", ignoreCase = true)) {
                val decoded = try {
                    // URLDecoder 会把 + 当空格；RFC 5987 里 + 就是 +，先转义掉
                    java.net.URLDecoder.decode(parts[2].replace("+", "%2B"), "UTF-8")
                } catch (e: Exception) {
                    null // 坏的百分号编码
                }
                if (decoded != null) return decoded
            }
        }
        return token(CD_FILENAME)
    }
}
