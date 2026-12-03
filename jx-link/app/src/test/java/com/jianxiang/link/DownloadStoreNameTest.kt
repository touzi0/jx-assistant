package com.jianxiang.link

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder
import java.io.File

/**
 * 落盘文件名规则的回归：sanitize / nameFromResponse / uniqueFile 都是纯函数，
 * JVM 上直接测（android.jar 方法走默认值）。真机效果见模拟器验收。
 */
class DownloadStoreNameTest {

    @get:Rule
    val tmp = TemporaryFolder()

    private fun bytes(s: String) = s.toByteArray(Charsets.UTF_8).size

    @Test
    fun sanitize_keepsChinese_replacesIllegal() {
        assertEquals("季度报告.pdf", DownloadStore.sanitize("季度报告.pdf"))
        assertEquals("计划_v2_最终_版_____.pdf", DownloadStore.sanitize("计划:v2?最终\"版\"<>*|.pdf"))
        assertEquals("a_b_c.pdf", DownloadStore.sanitize("a/b\\c.pdf"))
        assertEquals("a_b.pdf", DownloadStore.sanitize("a\u0000b.pdf"))
    }

    @Test
    fun sanitize_emptyAndDots() {
        assertEquals("", DownloadStore.sanitize(null))
        assertEquals("", DownloadStore.sanitize("   "))
        assertEquals("", DownloadStore.sanitize("."))
        assertEquals("", DownloadStore.sanitize(".."))
        assertEquals("", DownloadStore.sanitize("..."))
        assertEquals("隐藏文件.pdf", DownloadStore.sanitize(".隐藏文件.pdf"))
        assertEquals("报告.pdf", DownloadStore.sanitize(" 报告.pdf. "))
    }

    @Test
    fun sanitize_truncatesByBytes_keepingExt() {
        val r = DownloadStore.sanitize("超长文件名".repeat(30) + ".pdf") // 450 + 4 字节
        assertTrue(r.endsWith(".pdf"))
        assertEquals("超长文件名".repeat(13), r.removeSuffix(".pdf")) // 65 字 = 195 字节
        assertEquals(199, bytes(r))
    }

    @Test
    fun sanitize_truncation_doesNotSplitSurrogatePairs() {
        val r = DownloadStore.sanitize("😀".repeat(120) + ".pdf") // 每个 4 字节
        assertEquals("😀".repeat(49) + ".pdf", r)
        assertEquals(200, bytes(r))
    }

    @Test
    fun sanitize_longSuffixIsNotAnExtension() {
        // 点后超过 5 个字符不算扩展名：整体按字节截，不会把它当扩展名留着
        val r = DownloadStore.sanitize("报告.abcdefghij")
        assertTrue(bytes(r) <= 200)
        assertEquals("报告.abcdefghij", r)
    }

    @Test
    fun nameFromResponse_rfc5987() {
        val url = "http://h/api/sessions/s/delivery/download?path=x"
        assertEquals(
            "季度报告.pdf",
            DownloadStore.nameFromResponse(url, "attachment; filename*=UTF-8''%E5%AD%A3%E5%BA%A6%E6%8A%A5%E5%91%8A.pdf", "application/octet-stream"),
        )
        // RFC 5987 里 + 不是空格
        assertEquals("a+b.pdf", DownloadStore.nameFromResponse(url, "attachment; filename*=UTF-8''a+b.pdf", null))
        // 带引号的值
        assertEquals("报告.pdf", DownloadStore.nameFromResponse(url, "attachment; filename*=UTF-8''\"%E6%8A%A5%E5%91%8A.pdf\"", null))
        // 不合规的 filename*（非 UTF-8 / 坏百分号编码）退到 filename=
        assertEquals("fallback.pdf", DownloadStore.nameFromResponse(url, "attachment; filename*=ISO-8859-1''x.pdf; filename=fallback.pdf", null))
        assertEquals("fallback.pdf", DownloadStore.nameFromResponse(url, "attachment; filename*=UTF-8''%zz.pdf; filename=\"fallback.pdf\"", null))
    }

    @Test
    fun nameFromResponse_plainFilename() {
        assertEquals("报告.pdf", DownloadStore.nameFromResponse(null, "attachment; filename=\"报告.pdf\"", null))
        assertEquals("report.pdf", DownloadStore.nameFromResponse(null, "attachment; filename=report.pdf; size=1", null))
        // 头里的名字也过一遍清洗
        assertEquals("a_b.pdf", DownloadStore.nameFromResponse(null, "attachment; filename=\"a:b.pdf\"", null))
    }

    @Test
    fun nameFromResponse_fallbackAndMimeExt() {
        // 没头、没 URL：兜底名 + 按 mime 补扩展名
        assertEquals("下载文件.pdf", DownloadStore.nameFromResponse(null, null, "application/pdf"))
        assertEquals("下载文件", DownloadStore.nameFromResponse(null, null, "application/octet-stream"))
        // 头里的名字没扩展名：按 mime 补
        assertEquals("report.pdf", DownloadStore.nameFromResponse(null, "attachment; filename=report", "application/pdf"))
    }

    @Test
    fun uniqueFile_dedup() {
        val d = tmp.root
        File(d, "报告.pdf").writeText("x")
        File(d, "报告(1).pdf").writeText("x")
        assertEquals("新文件.pdf", DownloadStore.uniqueFile(d, "新文件.pdf", emptySet()).name)
        assertEquals("报告(2).pdf", DownloadStore.uniqueFile(d, "报告.pdf", emptySet()).name)
        // 正在下载的（还是 .part）也算占着名
        assertEquals("报告(2).pdf", DownloadStore.uniqueFile(d, "报告.pdf", setOf("报告.pdf")).name)
        assertEquals("报告(3).pdf", DownloadStore.uniqueFile(d, "报告.pdf", setOf("报告.pdf", "报告(1).pdf", "报告(2).pdf")).name)
        // 没扩展名的重名
        assertEquals("说明(1)", DownloadStore.uniqueFile(d, "说明", setOf("说明")).name)
    }
}
