package com.palmdesk.api

import android.app.Activity
import android.content.Intent
import android.content.res.Configuration
import android.os.Bundle
import android.view.KeyEvent

// The contract between the shell (the installed APK) and the core (our code,
// loaded at runtime and updated without reinstalling). Changing anything here
// needs a new shell: bump palmdesk.shellApi.

/** One screen of the app; the shell's activity forwards its lifecycle. */
interface Screen {
    fun onCreate(state: Bundle?)
    fun onStart()
    fun onResume()
    fun onPause()
    fun onStop()
    fun onDestroy()

    /** Returns true when the screen handled Back itself. */
    fun onBackPressed(): Boolean
    fun onWindowFocusChanged(hasFocus: Boolean)
    fun onConfigurationChanged(config: Configuration)
    fun onNewIntent(intent: Intent)

    /** Returns true when the screen consumed the key. */
    fun dispatchKeyEvent(event: KeyEvent): Boolean
    fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?)
}

/** What the shell offers the core. */
interface Shell {
    /** The shell's API level (palmdesk.shellApi). */
    fun shellApi(): Int
    fun versionCode(): Int
    fun versionName(): String

    /** The core version running now, and the one inside the APK. */
    fun coreVersion(): Int
    fun bundledCoreVersion(): Int

    /** Base64 public key that signs updates. */
    fun releaseKey(): String

    /**
     * Checks and stores a downloaded core: the manifest must be signed by
     * the release key and name this dex by its SHA-256. Returns null when
     * stored, else why not. It runs from the next start.
     */
    fun installCore(manifest: String, sig: String, dex: ByteArray): String?

    /** The running core works; stop treating it as on trial. */
    fun markHealthy()

    /** Restarts the app (to run a newly installed core). */
    fun restart(activity: Activity)
}

/** The core's entry point: com.palmdesk.core.Entry implements it. */
interface Core {
    fun screen(kind: String, activity: Activity, shell: Shell): Screen
}
