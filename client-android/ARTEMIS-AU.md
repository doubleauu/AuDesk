# Artemis AU

This Android fork is based on Artemis v20.2.6. Its Android package is `io.github.doubleauu.artemis`. It installs alongside the original Artemis and the earlier local test app. The first install has its own settings and pairing identity.

## Build a release

Clone with `--recurse-submodules` or run `git submodule update --init --recursive`. Build with JDK 21, Android SDK 36, and NDK 28.2.13676358. Download or build the matching ARM64 AAR from [Apollo ICE v0.1.0](https://github.com/doubleauu/apollo-ice/releases/tag/v0.1.0).

```powershell
.\scripts\build-touchpad-test.ps1 `
    -SigningDirectory '<private path to the signing files>' `
    -ApolloIceAar '<path to apolloice-0.1.0-arm64.aar>' `
    -ApolloRouteDiscoveryUrl 'https://remote.example.net/__apollo_route_<id>/route' `
    -ApolloRouteHostCertSha256 '<Apollo host certificate SHA-256>' `
    -ApolloRouteRelayIpv4 '203.0.113.10' `
    -ApolloRouteRelayIpv6 '2001:db8::10'
```

Omit the discovery URL and host certificate fingerprint together for a build that uses standard manual connections. The STUN default is UDP 3478 on the HTTPS discovery host. Set `-ApolloRouteStunUrl` when using a different STUN endpoint. The package can use the saved host address when automatic discovery is unavailable.

For your first install, pair the app with Apollo and enroll that app's public certificate in the ICE signaling service. See the [bridge deployment instructions](https://github.com/doubleauu/apollo-ice). Keep your device profiles, deployment tokens, and APK signing private key outside Git.

## Maintain releases

- Keep the same application ID and signing identity for updates. Store an encrypted backup of the signing files. Increase `-VersionCode` with every release and set a numeric `-VersionSuffix`. The default APK file name uses the built version.
- Run the build and tests, verify the Android manifest and signature, and record the bridge version in the release notes. Tag the tested commit and attach the signed APK and its SHA-256 checksum.
- Keep the display name **Artemis AU**. Describe new features in [CHANGELOG.md](CHANGELOG.md), release notes, and commits.
