package com.jianxiang.link

import org.junit.Assert.assertEquals
import org.junit.Test

/**
 * 扫码 upsert 规则（2026-12-07 老板口径）：同一台设备（id=设备号 / host:port）换链接
 * 再扫码，直接更新原条目且保留备注；新设备才新增；历史遗留的重复条目顺手合并。
 */
class DeviceStoreUpsertTest {

    private fun relay(
        id: String, pk: String, host: String = "gw.example.com", port: Int = 9000,
        addedAt: Long = 1000L, alias: String = "",
    ) = Dev(
        id = id, name = id, kind = "relay", scheme = "https", host = host, port = port,
        pairKey = pk, url = "", addedAt = addedAt, alias = alias,
    )

    private fun lan(scheme: String, addedAt: Long = 100L, alias: String = "") = Dev(
        id = "192.168.0.5:8443", name = "192.168.0.5", kind = "lan", scheme = scheme,
        host = "192.168.0.5", port = 8443, pairKey = "",
        url = "$scheme://192.168.0.5:8443/", addedAt = addedAt, alias = alias,
    )

    @Test
    fun 新设备_追加一条() {
        val (out, r) = DeviceStore.mergeUpsert(emptyList(), relay("PC1", "pk1"))
        assertEquals(UpsertResult.ADDED, r)
        assertEquals(1, out.size)
        assertEquals("pk1", out[0].pairKey)
    }

    @Test
    fun 重复扫码同链接_原样保留() {
        val (out, r) = DeviceStore.mergeUpsert(listOf(relay("PC1", "pk1")), relay("PC1", "pk1"))
        assertEquals(UpsertResult.UNCHANGED, r)
        assertEquals(1, out.size)
    }

    @Test
    fun 换新二维码_更新链接_备注与添加时间保留() {
        val old = relay("PC1", "pk-old", addedAt = 111L, alias = "办公室电脑")
        val (out, r) = DeviceStore.mergeUpsert(listOf(old), relay("PC1", "pk-new"))
        assertEquals(UpsertResult.UPDATED, r)
        assertEquals(1, out.size)
        assertEquals("pk-new", out[0].pairKey)
        assertEquals("办公室电脑", out[0].alias)   // 备注名保留
        assertEquals(111L, out[0].addedAt)          // 添加时间保留
        assertEquals("PC1", out[0].name)            // 显示名保留
    }

    @Test
    fun 换网关地址_更新host与port() {
        val old = relay("PC1", "pk1", host = "old-gw.example.com", port = 8000, alias = "车间那台")
        val (out, r) =
            DeviceStore.mergeUpsert(listOf(old), relay("PC1", "pk1", host = "new-gw.example.com", port = 9443))
        assertEquals(UpsertResult.UPDATED, r)
        assertEquals("new-gw.example.com", out[0].host)
        assertEquals(9443, out[0].port)
        assertEquals("车间那台", out[0].alias)
    }

    @Test
    fun 不同设备_各一条() {
        val (out, r) = DeviceStore.mergeUpsert(listOf(relay("PC1", "pk1")), relay("PC2", "pk2"))
        assertEquals(UpsertResult.ADDED, r)
        assertEquals(2, out.size)
        assertEquals(setOf("PC1", "PC2"), out.map { it.id }.toSet())
    }

    @Test
    fun 老数据同设备两条_扫码顺手合并() {
        // 早期版本可能留下的重复：早的那条有备注、晚的那条链接较新
        val a = relay("PC1", "pk-old", addedAt = 100L, alias = "办公室电脑")
        val b = relay("PC1", "pk-mid", addedAt = 200L)
        val (out, r) = DeviceStore.mergeUpsert(listOf(a, b), relay("PC1", "pk-new"))
        assertEquals(UpsertResult.UPDATED, r)
        assertEquals(1, out.size)
        assertEquals("pk-new", out[0].pairKey)     // 链接以本次扫码为准
        assertEquals("办公室电脑", out[0].alias)      // 备注不丢
        assertEquals(100L, out[0].addedAt)          // 添加时间取最早
    }

    @Test
    fun 老数据重复_扫码链接恰好相同_只合并不打扰() {
        val a = relay("PC1", "pk1", addedAt = 100L, alias = "办公室电脑")
        val b = relay("PC1", "pk1", addedAt = 200L)
        val (out, r) = DeviceStore.mergeUpsert(listOf(a, b), relay("PC1", "pk1"))
        assertEquals(UpsertResult.UNCHANGED, r)     // 链接没变，但重复条目被合并掉了
        assertEquals(1, out.size)
        assertEquals("办公室电脑", out[0].alias)
    }

    @Test
    fun lan设备_scheme升级_同id更新() {
        val (out, r) = DeviceStore.mergeUpsert(listOf(lan("http", alias = "家里台式机")), lan("https"))
        assertEquals(UpsertResult.UPDATED, r)
        assertEquals("https://192.168.0.5:8443/", out[0].url)
        assertEquals("家里台式机", out[0].alias)
    }

    @Test
    fun 合并不影响其他设备_列表顺序保留() {
        val pc1 = relay("PC1", "pk1", alias = "一号机")
        val pc2 = relay("PC2", "pk2")
        val (out, r) = DeviceStore.mergeUpsert(listOf(pc1, pc2), relay("PC2", "pk2b"))
        assertEquals(UpsertResult.UPDATED, r)
        assertEquals(listOf("PC1", "PC2"), out.map { it.id })  // 顺序不乱
        assertEquals("pk2b", out[1].pairKey)
        assertEquals("一号机", out[0].alias)
    }
}
