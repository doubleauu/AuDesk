# Changelog

## 20.2.6.4

- Add Apollo connection route mode selection (`Auto probe`, `Prefer P2P direct`, `Prefer campus direct`, `Prefer IPv6 relay`, `Prefer IPv4 relay`) and an enabled-by-default automatic fallback toggle in General Settings (hidden on builds without configured Apollo routing).
- Keep the default `Auto probe` order (`P2P -> Campus direct -> IPv6 relay -> IPv4 relay`) unchanged while deduplicating remaining fallback routes when a preferred route fails, and failing fast without slow fallback when auto fallback is disabled.
- Add a bottom-start quick route switch button in `AppView` for configured Apollo hosts that stays synchronized with Settings and any active profile route override.
- Show a real-time, cancellable route selection progress dialog during app launch (`ServerHelper.doStart`) that reports active probe and fallback stages, immediately cancels in-flight ICE/HTTP/UDP/paired-host checks on Cancel, Back, or activity teardown, and prevents leaked ICE bridges or stale launches.

Verified on Xiaomi Pad 6S Pro and with 115 unit tests (24 route/config/UI, 44 physical keyboard, 47 touchpad).

## 20.2.6.3

- Add full physical keyboard compatibility for non-rooted Android and Xiaomi HyperOS tablets: scan-code-first mapping, HyperOS `Esc` and `PrintScreen` / keypad fixes, and automatic remote key release on focus loss, pause, ungrab, disconnect, or accessibility lifecycle teardown.
- Keep single-press top-row media/system keys local to the tablet (preventing consumer keys from sending stray characters to Apollo) while preserving native `Fn` `F1–F12` passthrough.
- Add the Right Alt compact shortcut layer: tap Right Alt alone for a clean Windows key, hold `Right Alt + Space` as a Win modifier for combinations (`Win + E/D/Tab/arrows/1–9/Shift+S`), and hold Right Alt for `F1–F12`, navigation/editing keys, `Alt+Tab` window switching (`Esc` cancels), and utility keys.
- Add an enabled-by-default option to suppress standalone physical Windows/Meta key taps while flushing `Win` before combinations, avoiding simultaneous HyperOS and Windows triggers.
- Add accessibility service status verification and safe settings navigation while keeping the `io.github.doubleauu.artemis` identity, release signing, touchpad enhancements, and [Apollo ICE 0.1.0](https://github.com/doubleauu/apollo-ice/releases/tag/v0.1.0) integration intact.

Verified on Xiaomi Pad 6S Pro with the official Xiaomi magnetic keyboard and 96 unit tests.

## 20.2.6.1

- First release as Artemis AU with application ID `io.github.doubleauu.artemis`.
- Improve Xiaomi touchpad click and drag handling, add vertical scroll direction control and optional event diagnostics.
- Select an Apollo route before launching Desktop. Try authenticated ICE, local discovery, and available IPv6/IPv4 relay routes.
- Integrate [Apollo ICE 0.1.0](https://github.com/doubleauu/apollo-ice/releases/tag/v0.1.0) with the existing Apollo pairing and stream encryption.

The earlier test package was verified on a campus network, including cross-subnet direct streaming. This release uses a new application identity and requires new device pairing and ICE enrollment. Previous installations can stay available as a fallback.
