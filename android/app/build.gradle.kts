import java.security.MessageDigest
import java.util.Properties
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

fun prop(name: String) = providers.gradleProperty(name).get()
val appVersionCode = prop("palmdesk.versionCode").toInt()
val appVersionName = prop("palmdesk.versionName")
val shellApi = prop("palmdesk.shellApi").toInt()
val coreVersion = prop("palmdesk.coreVersion").toInt()
val coreMinShell = prop("palmdesk.coreMinShell").toInt()

// The key the APK is signed with: keystore/palmdesk.jks, its passwords in
// keystore/keystore.properties (storePassword, keyAlias, keyPassword).
// Neither is checked in. Without them the APK is signed with Android's debug
// key: enough to try the app, not to hand it out (an update must be signed
// with the key of the app it replaces).
val keyProps = Properties().apply {
    val f = rootProject.file("keystore/keystore.properties")
    if (f.exists()) f.inputStream().use { load(it) }
}
val ownKey = rootProject.file("keystore/palmdesk.jks").exists() && keyProps.getProperty("storePassword") != null

// The public half of the key that signs updates (cmd/publish -genkey).
val releasePub = rootProject.file("keystore/update-release.pub").let { if (it.exists()) it.readText().trim() else "" }

android {
    namespace = "com.palmdesk.app"
    compileSdk = 36

    defaultConfig {
        applicationId = "com.palmdesk.app"
        minSdk = 26
        targetSdk = 35
        versionCode = appVersionCode
        versionName = appVersionName
        ndk { abiFilters += listOf("arm64-v8a", "x86_64") }
        buildConfigField("int", "SHELL_API", "$shellApi")
        buildConfigField("String", "RELEASE_PUB", "\"$releasePub\"")
    }

    buildFeatures { buildConfig = true }

    signingConfigs {
        if (ownKey) {
            create("palm") {
                storeFile = rootProject.file("keystore/palmdesk.jks")
                storePassword = keyProps.getProperty("storePassword")
                keyAlias = keyProps.getProperty("keyAlias")
                keyPassword = keyProps.getProperty("keyPassword")
            }
        }
    }

    buildTypes {
        val key = signingConfigs.getByName(if (ownKey) "palm" else "debug")
        getByName("debug") { signingConfig = key }
        getByName("release") {
            // Never shrink the shell: the core uses library classes the
            // shell itself does not.
            isMinifyEnabled = false
            signingConfig = key
        }
    }

    sourceSets.getByName("main").assets.srcDir(layout.buildDirectory.dir("generated/coreAssets"))

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

kotlin {
    compilerOptions { jvmTarget.set(JvmTarget.JVM_17) }
}

dependencies {
    implementation(project(":api"))
    implementation("io.github.webrtc-sdk:android:150.7871.09")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
}

// Packs the core's dex into the APK (assets/core.dex, the version every
// install starts with) and into build/palmdesk for cmd/publish. Android's
// build spreads a project's classes over several dex "buckets"; d8 merges
// them into the single file the shell loads.
val coreDexDir = project(":core").layout.buildDirectory.dir("intermediates/dex/debug/mergeProjectDexDebug")
val sdkDir = Properties().apply {
    val f = rootProject.file("local.properties")
    if (f.exists()) f.inputStream().use { load(it) }
}.getProperty("sdk.dir") ?: System.getenv("ANDROID_HOME") ?: ""
val packCore = tasks.register("packCore") {
    dependsOn(":core:mergeProjectDexDebug")
    val assetsOut = layout.buildDirectory.dir("generated/coreAssets")
    val publishOut = layout.buildDirectory.dir("palmdesk")
    val mergeDir = layout.buildDirectory.dir("tmp/coreMerge")
    inputs.dir(coreDexDir)
    outputs.dir(assetsOut)
    outputs.dir(publishOut)
    doLast {
        val parts = coreDexDir.get().asFile.walkTopDown().filter { it.isFile && it.name.endsWith(".dex") }.sortedBy { it.path }.toList()
        require(parts.isNotEmpty()) { "no core dex found in ${coreDexDir.get().asFile}" }
        val d8 = File(sdkDir, "build-tools").listFiles()
            ?.sortedByDescending { it.name }
            ?.map { File(it, if (System.getProperty("os.name").startsWith("Windows")) "d8.bat" else "d8") }
            ?.firstOrNull { it.exists() } ?: throw GradleException("d8 not found under $sdkDir/build-tools")
        val out = mergeDir.get().asFile.apply { deleteRecursively(); mkdirs() }
        val cmd = listOf(d8.path, "--min-api", "26", "--output", out.path) + parts.map { it.path }
        val proc = ProcessBuilder(cmd).redirectErrorStream(true).start()
        val log = proc.inputStream.bufferedReader().readText()
        if (proc.waitFor() != 0) throw GradleException("d8 failed:\n$log")
        val merged = out.listFiles { f -> f.name.endsWith(".dex") }?.toList() ?: emptyList()
        require(merged.size == 1) { "the core must fit in one dex file, d8 made: ${merged.map { it.name }}" }
        val dex = merged[0].readBytes()
        val sha = MessageDigest.getInstance("SHA-256").digest(dex).joinToString("") { "%02x".format(it) }
        val info = """{"ver":$coreVersion,"minShell":$coreMinShell,"sha256":"$sha"}"""
        val a = assetsOut.get().asFile.apply { mkdirs() }
        File(a, "core.dex").writeBytes(dex)
        File(a, "core.json").writeText(info)
        val p = File(publishOut.get().asFile, "core").apply { mkdirs() }
        File(p, "core.dex").writeBytes(dex)
        File(p, "core.json").writeText(info)
        File(publishOut.get().asFile, "shell.json").writeText("""{"code":$appVersionCode,"name":"$appVersionName","shell":$shellApi}""")
    }
}
tasks.named("preBuild") { dependsOn(packCore) }
