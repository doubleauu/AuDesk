# Artemis AU

This Android fork is based on Artemis v20.2.6. Its Android package is `io.github.doubleauu.artemis`. It installs alongside the original Artemis and the earlier local test app. The first install has its own settings and pairing identity.

## Build a release

Build with JDK 21, Android SDK 36, and NDK 28.2.13676358. Use the existing release signing identity for APK updates.

```powershell
.\scripts\build-generic-apk.ps1 -SigningDirectory '<private signing directory>'
```

Scan the host's AuDesk invite after installing the APK, then complete Apollo PIN pairing. Manual native Apollo connections are also available. Keep device profiles, enrollment tokens, and signing credentials outside Git. [AuDesk deployment and pairing](../README.md)

## Maintain releases

- Keep the same application ID and signing identity for updates. Store an encrypted backup of the signing files. Increase `-VersionCode` with every release and set a numeric `-VersionSuffix`. The default APK file name uses the built version.
- Run the full unit suite, build and verify the manifest and signature, then attach the signed APK and its SHA-256 checksum to the release.
- Keep the display name **Artemis AU**. Describe new features in [CHANGELOG.md](CHANGELOG.md), release notes, and commits.
