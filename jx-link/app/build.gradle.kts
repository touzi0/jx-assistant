plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

android {
    namespace = "com.jianxiang.link"
    compileSdk = 35

    defaultConfig {
        applicationId = "com.jianxiang.link"
        minSdk = 26          // 与主壳一致（Android 8.0 起）
        targetSdk = 34       // 无 W^X 需求，锚新一些；35 会强制 edge-to-edge，34 免处理
        versionCode = 2026120701
        versionName = "20261207-1"
    }

    signingConfigs {
        create("release") {
            // 开发自用签名：build.sh 首次生成 app/debug.keystore
            val ksPath = file("debug.keystore")
            if (ksPath.exists()) {
                storeFile = ksPath
                storePassword = "jianxiang"
                keyAlias = "jianxiang"
                keyPassword = "jianxiang"
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            if (file("debug.keystore").exists()) {
                signingConfig = signingConfigs.getByName("release")
            }
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    kotlinOptions {
        jvmTarget = "17"
    }
    testOptions {
        unitTests.isReturnDefaultValues = true // JVM 单测里 android.jar 的方法返回默认值而不抛「not mocked」
    }
}

// Gradle 的测试进程在中文路径下找不到测试类（类路径里的非 ASCII 目录/包挂不上它的
// ClassLoader：扫得到 .class、加载却 ClassNotFoundException；换成 ASCII 路径同一份代码就过）。
// 跑 JVM 单测前把类路径里带中文的条目镜像到系统临时目录（ASCII）再挂上去；只影响单测任务。
tasks.withType<Test>().configureEach {
    val mirror = file("${System.getProperty("java.io.tmpdir")}/jxlink-test-classes")
    doFirst {
        val swapped = classpath.files.filter { it.exists() }.mapIndexed { i, f ->
            if (f.path.all { it.code < 128 }) f else {
                val to = File(mirror, "$i-${f.name}")
                if (f.isDirectory) f.copyRecursively(to, overwrite = true) else f.copyTo(to, overwrite = true)
                to
            }
        }
        classpath = files(swapped)
    }
}

dependencies {
    testImplementation("junit:junit:4.13.2")
    implementation("androidx.core:core-ktx:1.15.0")
    // ComponentActivity（LifecycleOwner，CameraX 绑定生命周期用）
    implementation("androidx.activity:activity:1.9.3")
    // 多 Profile（每台电脑独立缓存域）+ ProfileStore（按设备清缓存）
    implementation("androidx.webkit:webkit:1.12.1")
    // 扫码：CameraX 预览/分析 + ZXing 解码（无 ML Kit，不依赖 GMS，体积小）
    implementation("androidx.camera:camera-core:1.3.4")
    implementation("androidx.camera:camera-camera2:1.3.4")
    implementation("androidx.camera:camera-lifecycle:1.3.4")
    implementation("androidx.camera:camera-view:1.3.4")
    implementation("com.google.zxing:core:3.5.3")
}
