import org.jetbrains.kotlin.gradle.dsl.JvmTarget

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
    id("org.jetbrains.kotlin.plugin.compose")
}

android {
    namespace = "app.fresta"
    compileSdk = 36

    defaultConfig {
        applicationId = "io.github.morkin1792.fresta"
        minSdk = 26
        targetSdk = 36
        // 1.4.2 has the code 1004002. ../build.sh raises the number.
        val version = rootDir.resolve("../VERSION").readText().trim()
        val (major, minor, patch) = version.split(".").map { it.toInt() }
        versionCode = major * 1000000 + minor * 1000 + patch
        versionName = version
    }
    // The key of published releases. Android installs an update only when it is
    // signed with the same key as the app already on the phone. make-key.sh
    // puts the file into release.jks here. The file is the secret; the password is not, as it would only ever be
    // kept beside the file.
    val keystore = file(System.getenv("KEYSTORE")?.ifEmpty { null } ?: rootDir.resolve("release.jks")).takeIf { it.isFile }
    if (keystore != null) {
        signingConfigs.create("published") {
            storeFile = keystore
            storePassword = "fresta"
            keyAlias = "fresta"
            keyPassword = "fresta"
        }
    }
    buildTypes {
        release {
            // Without the key the app stays unsigned, and Android does not install it.
            // Never a debug key: such an app could not be updated by a published one.
            signingConfig = signingConfigs.findByName("published")
        }
    }
    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
    buildFeatures {
        compose = true
    }
    // The Go library is about 40 MB per CPU type, so build one APK per type
    // (most phones are arm64-v8a) plus a universal one that runs on both.
    splits {
        abi {
            isEnable = true
            reset()
            include("arm64-v8a", "armeabi-v7a")
            isUniversalApk = true
        }
    }
}

// No debug builds: they are signed with a key of this computer only.
androidComponents {
    beforeVariants(selector().withBuildType("debug")) { it.enable = false }
}

kotlin {
    compilerOptions {
        jvmTarget.set(JvmTarget.JVM_17)
    }
}

dependencies {
    // The tunnel itself: Go code built by ../build.sh (gomobile).
    implementation(files("libs/core.aar"))

    implementation(platform("androidx.compose:compose-bom:2025.12.01"))
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.ui:ui")
    implementation("androidx.activity:activity-compose:1.11.0")
    implementation("androidx.core:core-ktx:1.17.0")
    implementation("androidx.lifecycle:lifecycle-runtime-compose:2.9.4")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.10.2")
    implementation("com.googlecode.libphonenumber:libphonenumber:9.0.46")
    implementation("com.journeyapps:zxing-android-embedded:4.3.0") // scans access codes
    testImplementation("junit:junit:4.13.2")
}
