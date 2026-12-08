pluginManagement {
    repositories {
        google()
        mavenCentral()
        gradlePluginPortal()
    }
}
dependencyResolutionManagement {
    repositoriesMode.set(RepositoriesMode.FAIL_ON_PROJECT_REPOS)
    repositories {
        google()
        mavenCentral()
    }
}
rootProject.name = "palmdesk"

// app:  the shell, installed once (APK). It loads the core at runtime.
// api:  the interfaces between shell and core (part of the shell).
// core: all of our app code, built into one dex file that phones download
//       and load without reinstalling (the "hot update").
include(":app", ":api", ":core")
