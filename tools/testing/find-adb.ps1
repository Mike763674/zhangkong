# Sets $adb for the scripts beside it. adb comes with the Android SDK: where
# ANDROID_HOME says, or where android\local.properties says (Android Studio
# writes sdk.dir into that file), or whatever "adb" is on the PATH.
$adb = 'adb'
$sdk = @($env:ANDROID_HOME, $env:ANDROID_SDK_ROOT) | Where-Object { $_ } | Select-Object -First 1
$props = Join-Path $PSScriptRoot '..\..\android\local.properties'
if (-not $sdk -and (Test-Path $props)) {
    $line = Get-Content $props | Where-Object { $_ -match '^\s*sdk\.dir\s*=' } | Select-Object -First 1
    # A properties file writes C:\Sdk as C\:\\Sdk.
    if ($line) { $sdk = (($line -replace '^\s*sdk\.dir\s*=\s*', '') -replace '\\\\', '\') -replace '\\:', ':' }
}
if ($sdk -and (Test-Path (Join-Path $sdk 'platform-tools\adb.exe'))) { $adb = Join-Path $sdk 'platform-tools\adb.exe' }
