import java.util.Properties
import org.jetbrains.kotlin.gradle.dsl.JvmTarget

// The core is built as an app only so Android's tools compile and dex it;
// this APK is never installed. The shell takes the dex of this project's own
// classes (mergeProjectDexDebug: no libraries in it) and ships it as the
// core; libraries come from the shell at runtime.
plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

val coreVersion = providers.gradleProperty("palmdesk.coreVersion").get().toInt()

// The server the app talks to, and the pin of its certificate (what
// `palmdesk-server -print-pin` says). They are not in the source:
// android/keystore/server.properties, which is not checked in, has
//     server=wss://HOST:3478/ws
//     pin=...
// cmd/publish reads the same file.
val serverProps = Properties().apply {
    val f = rootProject.file("keystore/server.properties")
    if (f.exists()) {
        f.inputStream().use { load(it) }
    } else {
        logger.warn("palmdesk: android/keystore/server.properties is missing: this build of the app knows no server (see the README)")
    }
}
val serverUrl = serverProps.getProperty("server", "").trim()
val serverBase = serverUrl.replaceFirst("wss://", "https://").replaceFirst("ws://", "http://").removeSuffix("/ws")
val serverPin = serverProps.getProperty("pin", "").trim()

android {
    namespace = "com.palmdesk.core"
    compileSdk = 36

    defaultConfig {
        applicationId = "com.palmdesk.core"
        minSdk = 26
        targetSdk = 35
        versionCode = coreVersion
        versionName = "core-$coreVersion"
        buildConfigField("int", "CORE_VERSION", "$coreVersion")
        buildConfigField("String", "SERVER", "\"$serverUrl\"")
        buildConfigField("String", "SERVER_BASE", "\"$serverBase\"")
        buildConfigField("String", "SERVER_PIN", "\"$serverPin\"")
    }

    buildFeatures { buildConfig = true }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

kotlin {
    compilerOptions { jvmTarget.set(JvmTarget.JVM_17) }
}

dependencies {
    // Same versions as the shell, which provides them at runtime.
    implementation(project(":api"))
    implementation("io.github.webrtc-sdk:android:150.7871.09")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")
}
