import java.util.Properties

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

// Two keys: android-release signs the sideloaded channel APK, android-play
// is the Google Play upload key (Play holds the app signing key). Owner
// decision 2026-10-29: the two installs do not need to update into each other.
fun keyFile(name: String, ext: String): File {
    val dir = listOfNotNull(
        System.getenv("FILEES_ANDROID_HOME")?.let { file(it) },
        file("/home/acme/.filees"),
        file("${System.getProperty("user.home")}/.filees"),
    ).firstOrNull { file("$it/$name.p12").isFile } ?: file("${System.getProperty("user.home")}/.filees")
    return file("$dir/$name.$ext")
}
val releaseKeystore = keyFile("android-release", "p12")
val releaseKeyProps = keyFile("android-release", "properties")
val playKeystore = keyFile("android-play", "p12")
val playKeyProps = keyFile("android-play", "properties")
val taskNames = gradle.startParameter.taskNames
val buildingChannel = taskNames.any { it.contains("Release", ignoreCase = true) }
val buildingPlay = taskNames.any { it.contains("Play", ignoreCase = true) }
// Both are release builds and carry the same clean-source guards.
val buildingRelease = buildingChannel || buildingPlay
if (buildingChannel && (!releaseKeystore.isFile || !releaseKeyProps.isFile)) {
    error("Release APK requires ${releaseKeystore}. Debug builds do not use this key.")
}
if (buildingPlay && (!playKeystore.isFile || !playKeyProps.isFile)) {
    error("Google Play bundle requires the upload key ${playKeystore}.")
}

// Share the product version with desktop. Every source revision has a larger
// Android versionCode; dirty/mixed working copies stay visibly developer builds.
val sourceRoot = rootProject.projectDir.parentFile
val productVersion = file("$sourceRoot/VERSION").readText().trim()
val svnProcess = ProcessBuilder("svnversion", sourceRoot.absolutePath).redirectErrorStream(true).start()
val sourceStamp = svnProcess.inputStream.bufferedReader().readText().trim()
check(svnProcess.waitFor() == 0 && Regex("[0-9]+(:[0-9]+)?[MSP]*").matches(sourceStamp)) {
    "Cannot determine Android source revision: $sourceStamp"
}
val sourceCode = Regex("[0-9]+").findAll(sourceStamp).last().value.toInt()
check(sourceCode in 56..2100000000) { "Android source revision must advance versionCode" }
if (buildingRelease) check(Regex("[0-9]+").matches(sourceStamp)) {
    "Release APK requires a clean, uniform SVN working copy; got $sourceStamp"
}

android {
    namespace = "net.filees.mobile"
    compileSdk = 36

    defaultConfig {
        testInstrumentationRunner = "net.filees.mobile.CaptureInstrumentation"
        applicationId = "net.filees.mobile"
        minSdk = 24
        targetSdk = 36
        versionCode = sourceCode
        versionName = "$productVersion+r$sourceStamp"
        buildConfigField("boolean", "SELF_UPDATE", "true")
    }

    signingConfigs {
        create("release") {
            if (releaseKeystore.isFile && releaseKeyProps.isFile) {
                val props = Properties().apply { releaseKeyProps.inputStream().use { load(it) } }
                storeFile = releaseKeystore
                storePassword = props.getProperty("storePassword")
                keyAlias = props.getProperty("keyAlias")
                keyPassword = props.getProperty("keyPassword")
            }
        }
        create("play") {
            if (playKeystore.isFile && playKeyProps.isFile) {
                val props = Properties().apply { playKeyProps.inputStream().use { load(it) } }
                storeFile = playKeystore
                storePassword = props.getProperty("storePassword")
                keyAlias = props.getProperty("keyAlias")
                keyPassword = props.getProperty("keyPassword")
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            signingConfig = signingConfigs.getByName("release")
        }
        // Google Play: `./gradlew bundlePlay`. Play forbids an app updating
        // itself outside Play, so this build has no APK self-update: no
        // install permission or receiver (src/play/AndroidManifest.xml) and
        // AutoUpdate/ApkUpdate stay unreachable. The sideloaded channel build
        // (assembleRelease) is unchanged.
        create("play") {
            initWith(buildTypes.getByName("release"))
            signingConfig = signingConfigs.getByName("play")
            matchingFallbacks += listOf("release")
            buildConfigField("boolean", "SELF_UPDATE", "false")
        }
    }

    // lintVitalAnalyzeRelease crashes on this build host (opaque "25.0.4.1"
    // worker failure, no lint finding attached) - AGP 8.7.2 was only tested
    // up to compileSdk 35 (see the build's own warning) and this machine's
    // lint SDK component may have moved past what it expects. assembleRelease
    // otherwise builds and installs fine; run `./gradlew lint` by hand if you
    // want the report. 2026-09-26.
    lint {
        checkReleaseBuilds = false
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    buildFeatures {
        viewBinding = true
        buildConfig = true
    }
}

dependencies {
    // pkg/mobileclient/androidbind built via gomobile bind -- see
    // android/README.md for how to (re)generate this file. Not vendored in
    // SVN: it's a build artifact of committed Go source, not source itself.
    implementation(files("libs/filees-androidbind.aar"))

    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("androidx.constraintlayout:constraintlayout:2.2.0")
    implementation("com.google.android.material:material:1.12.0")
    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.recyclerview:recyclerview:1.3.2")
    implementation("androidx.work:work-runtime-ktx:2.9.1")
    implementation("androidx.biometric:biometric:1.1.0")
    implementation("androidx.lifecycle:lifecycle-process:2.8.7")

    // QR scanning for mobile pairing (concept doc §4.2). Deliberately ZXing,
    // not ML Kit: no Google Play Services dependency, works on any device
    // regardless of GMS availability -- a firm project preference, even at
    // the cost of a less polished scanner UX than ML Kit would give.
    implementation("com.journeyapps:zxing-android-embedded:4.3.0")
}
