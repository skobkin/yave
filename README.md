# YAVE [![status-badge](https://ci.skobk.in/api/badges/13/status.svg?events=push%2Ctag)](https://ci.skobk.in/repos/13)[![latest release](https://git.skobk.in/skobkin/yave/badges/release.svg)](https://git.skobk.in/skobkin/yave/releases)

YAVE (Yet Another Video Encoder) is a focused desktop FFmpeg transcoding
frontend written in Go and Fyne. It exposes a curated set of modern software
and VAAPI encoders, reusable YAML profiles, safe output templates, transparent
FFmpeg commands, progress reporting, logs, and cancellation. On multi-GPU
systems YAVE probes each render node through libva and automatically picks a
VAAPI device that can actually encode the selected codec.

![YAVE main window: Input tab](docs/images/ui_input.webp)

<details>
<summary>More screenshots: Trim, Video, Audio &amp; Subtitles, Output</summary>

### Trim

![Trim tab](docs/images/ui_trim.webp)

### Video

![Video tab](docs/images/ui_video.webp)

### Audio & Subtitles

![Audio & Subtitles tab](docs/images/ui_audio.webp)

### Output

![Output tab](docs/images/ui_output.webp)

</details>

## Requirements

- Go 1.26 or newer
- FFmpeg and ffprobe available in `PATH`, or configured in the application
- Linux desktop development libraries required by Fyne:
  - OpenGL development files
  - X11 development files
  - Wayland client and xkbcommon development files (Fyne 2.8 builds
    the Wayland backend by default on Linux)
  - `libgl1-mesa-dev xorg-dev libwayland-dev libxkbcommon-dev` on
    Debian/Ubuntu
- A VAAPI render device (`/dev/dri/renderD*`) for VAAPI profiles. When
  `libva.so.2` and `libva-drm.so.2` are installed, YAVE probes every render
  node and, with the device set to `(Auto)`, uses the first one that can
  encode the chosen codec and profile — decode-only nodes (for example
  NVIDIA's VA-API wrapper) are skipped. Without libva, automatic mode falls
  back to the first render node. An explicit `vaapi_device` in a profile
  always overrides the automatic choice. The same probe narrows the encoder
  and profile dropdowns: a VAAPI encoder or profile that no probed device can
  encode (for example `vp9_vaapi` on a GPU without VP9 encode) is hidden.
  Without probe data nothing is hidden.

## Build and run

```bash
go build -o yave ./cmd/yave
./yave
```

Input files can be passed as arguments or dropped onto the application window;
two or more make a [queue](#converting-several-files):

```bash
./yave /path/to/video.mkv
./yave /path/to/first.mkv /path/to/second.mkv
```

## Profiles and settings

Configuration is stored in the platform user configuration directory. On
Linux the default path is:

```text
~/.config/yave/config.yaml
```

The file is human-readable YAML and contains profiles, the startup default,
FFmpeg executable paths, and update-check settings. Built-in profiles are
installed when no profile configuration exists.

YAVE validates saved profiles against the encoders reported by the current
FFmpeg build. Unavailable or incompatible settings remain editable, but
conversion cannot start until validation errors are resolved.

## Converting several files

Dropping or passing two or more files makes a queue, listed on the Input tab,
and **Start** then converts its pending files one at a time with the current
profile. While the queue exists, a further drop, **Browse…**, **Recent** or a
typed path adds to it, also during a run, and clicking a row shows that file's
media information and command. Folders are skipped. When several files are
dropped, those that the open dialog would not list, such as subtitle files, are
left out too unless **All files** is checked; arguments are not filtered.

Each row shows whether its file is pending, converting, done, failed or
skipped, with the output or the reason. **Skip** leaves out a pending file or
stops the one being converted, and the queue goes on. **Remove** takes a file
off the list (not the one being converted), and **Clear** empties the list
between runs. A failed file does not stop the queue unless **Stop on first
error** is checked (off by default and not remembered).

The profile and FFmpeg settings are taken as they are when you press Start.
Every pending file is checked first: one that cannot be converted says why in
its row, and if none can, the run does not start. If outputs already exist, one
question covers all of them before the first conversion (**Overwrite**,
**Auto-rename**, **Skip those files** or **Cancel**), so the run needs no
further answers. Overwriting never applies to:

- another file in the queue, or an output the queue made from another file:
  the new output gets a numbered name instead. A file you queue while something
  is being converted is kept too: if that conversion was about to replace it,
  the conversion fails;
- a file the question did not name, or one that changed after you were asked:
  its conversion is skipped, or renamed if you chose Auto-rename. A file that
  appears or changes while the conversion is running is kept, and that
  conversion fails.

**Cancel** stops the whole queue. The interrupted file and those after it stay
pending, so Start resumes with them. To convert a finished, failed or skipped
file again, add it again.

Trimming is unavailable while files are queued. The whole run writes one log,
with a header for each file, and one notification reports the result. The queue
is not saved when YAVE quits.

## Update checks

Release builds check git.skobk.in for new YAVE releases at startup and every
12 hours, and the "Check for updates…" tray action runs a manual check any
time. When a newer release is found, YAVE shows a dialog with the changelog.
Nothing is installed until you press **Update**.

- **Update** downloads the release, verifies its SHA-256 checksum and replaces
  the `yave` executable. It needs write access to the directory that holds it,
  so a copy installed system-wide shows the button disabled with the reason.
- **Restart** starts the new version. The loaded file and trim selection are
  not restored. YAVE asks about unsaved profile changes first, and will not
  restart during a conversion. If you close the dialog, restart YAVE yourself.
- The previous version is kept beside the executable as `yave.go4updates.old`
  until the new one has started.
- With several YAVE windows open, only one installs at a time. Windows still
  running the old version say that an update is already installed until they
  are restarted.
- Versions 0.10.1 and older cannot update themselves: replace them by hand
  once.

Automatic checks are controlled by the `updates.check_automatically` setting
in `config.yaml` (enabled by default) and a matching toggle in the settings
dialog. Builds without a stamped version — including `go build -o yave
./cmd/yave` — are development builds: they never check automatically and are
never offered an update. The tray action stays available.

### For package maintainers

Build with `-tags no_selfupdate` to leave updates to your package manager. The
dialog still announces new releases, but the **Update** button is disabled and
the binary contains no self-update code. Stamp the version too, or the build
counts as a development build:

```bash
go build -tags no_selfupdate \
  -ldflags "-X git.skobk.in/skobkin/yave/internal/app.Version=<version>" \
  ./cmd/yave
```

## Trim timeline zoom

On long inputs the timeline can be zoomed for precise cuts: **Ctrl + mouse
wheel** zooms around the pointer, the plain wheel scrolls the zoomed window,
and dragging the thin overview bar along the bottom edge scrolls it too. The
toolbar buttons zoom out/in, fit the whole video and zoom to the selected
segment. The thumbnail strip is rebuilt for the visible range, and the zoom
resets when another input is loaded.

Chapters in the input (MKV, MP4, …) appear as amber markers on the timeline,
and hovering shows the chapter title next to the timestamp. **Segments from
chapters…** (visible only for inputs that have chapters) opens a checklist and
replaces the segment list with the chosen chapters; it asks first when that
would discard segments you edited. The previous/next marker buttons jump the
playhead between markers.

With **Snap** on (the default), dragging the playhead or a boundary handle
lands on markers and other segments' boundaries within about 8 pixels; hold
**Alt** to move freely. Snapping applies to mouse gestures only — typed
timecodes and keyboard stepping are never moved.

**Detect scenes** (shown only when your FFmpeg build has the `select`,
`metadata` and `scale` filters) scores the video in the background, with
progress and a Cancel button, and marks scene cuts in cyan on the timeline.
One pass records every cut above a low floor, so the **Threshold** slider
(lower finds more cuts) filters them instantly and is remembered in
`config.yaml` (`ui.scene_threshold`). Results are cached for the file while
the app runs, snapping and the marker buttons include them, and an export
cancels a running detection.

For inputs with audio, a **waveform** is drawn under the thumbnails once
trimming is enabled, to help place cuts at silences and speech boundaries. It
is computed by one background FFmpeg pass over the first audio stream (reduced
to a min/max envelope while it streams, so memory stays bounded for long
files), fills in progressively, follows the timeline zoom, is cached per file
while the app runs, and does not depend on the selected profile. A new input
or an export cancels it; after an export it restarts by itself.

With a stream-copy video profile, FFmpeg can only start a cut on a keyframe:
the output begins at the keyframe at or before **In**, while the end follows
**Out** to within a few frames. The timeline then shows keyframe ticks (grey,
read lazily for the visible range, only while 10 minutes or less are visible),
the In handle snaps back to a keyframe and the Out handle forward to one, and
the generic warning is replaced by the concrete start time, for example
"stream copy starts this cut at the keyframe 00:00:09.000, 1.000 s before
In". When keyframes cannot be read the generic warning stays.

## Trim playback

The Trim tab can play the input while you choose cut boundaries. The icon
strip above the timeline has **Play / Pause** (also Space on the timeline),
**previous / next segment** (select that segment and move the playhead to its
start, seeking while playing; "previous" restarts the current segment unless the
playhead is right at its start), **Play selection** (the selected segment from
In to Out), and **mute** with a **volume** slider. Every button has a tooltip,
which also says why a button is unavailable (no video, trimming off, an export
running). Clicking or dragging the timeline seeks while playing. Volume and mute
apply to live playback and are remembered in `config.yaml`
(`ui.playback_volume`, `ui.playback_muted`).

The **full-screen** button at the end of the strip (or a double-click on the
preview) puts the window into full-screen with just the preview, the time and
an auto-hiding control strip; **Esc**, another double-click or the strip's exit
button leaves it, restoring the window, its layout and keyboard focus. Playback
is never interrupted by entering or leaving. Space (play/pause), ←/→ (one
frame, or one second with Shift) and Ctrl+[ / Ctrl+] (set In / Out) work as in
the Trim tab. While full-screen, still frames are decoded wider (up to 1920 px,
matching the screen) and newly started playback up to 1280 px, instead of the
usual 640 px. Frames and audio are decoded by
the configured FFmpeg into a scaled preview (up to 640 px wide and 30 fps),
so no extra media libraries are needed.

Audio goes through the system's PulseAudio/PipeWire server or ALSA
(`libasound.so.2`), loaded at run time; no development headers are needed to
build. When no audio output can be opened, playback continues without sound
and says so. Playback is optional: manual frame stepping, In/Out entries and
exports work the same without it, and it is unavailable while an export runs
or for inputs without a video stream.

## Output templates

The default template is:

```text
{dir}/{name}_comp.{ext}
```

The built-in profiles use these templates: HEVC VAAPI 720p CQ →
`{dir}/{name}_comp.{ext}`, HEVC VAAPI Original Size CQ →
`{dir}/{name}_hevc.{ext}`, H.264 VAAPI 1080p → `{dir}/{name}_h264.{ext}`,
and x265 Software Archive → `{dir}/{name}_x265.{ext}`.

Supported placeholders are `{dir}`, `{name}`, `{ext}`, `{input_ext}`,
`{datetime}`, `{date}`, `{time}`, `{profile}`, `{codec}`, `{width}`,
`{height}`, `{video_settings}`, and `{audio_settings}`. The settings
placeholders serialize the encoder configuration into the filename (for
example `{name}__{video_settings}.{ext}` →
`movie__hevc_nvenc_main10_vbr2m_p4.mkv`), so experiments with quality,
preset, or codec profile produce distinguishable outputs. Placeholder
values are sanitized and templates containing unknown placeholders or
path traversal are rejected — the in-app help dialog (? next to the
template field) shows each placeholder with a worked example.

## Thanks

Special thanks to the people who helped shape YAVE.

### App icon

- [@lonelyowl](https://github.com/lonelyowl13)
- [@mychaelo](https://github.com/mychaelo)

## Verification

```bash
go test ./...
go vet ./...
go build ./cmd/yave
```
