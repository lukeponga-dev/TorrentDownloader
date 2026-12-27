# Torrent Downloader

A small Windows torrent client in a single `.exe`. No installer, no account.

## Use it

1. Double-click **TorrentDownloader.exe**. Windows SmartScreen may warn because
   the app isn't code-signed — choose **More info → Run anyway** if you trust
   the file you were given.
2. Your browser opens the app at `http://127.0.0.1:8734` (local only — nothing
   is exposed to your network or the internet).
3. Paste a **magnet link**, or drop a **.torrent file** onto the page. For
   multi-file torrents you choose which files to download, then press
   **Start download** (single-file torrents start straight away). You can
   change the selection any time from the Files list.
4. Downloads land in `Downloads\Torrent Downloader` by default. Change the
   folder in Settings; it applies to torrents you add afterwards.
5. Close the browser tab any time — downloads keep running while the app is
   open. Reopen the `.exe` to see them again; unfinished downloads resume.

Features: a download queue (max active downloads in Settings, default 3,
0 = unlimited; reorder with the Queue buttons, Force start bypasses it),
per-file selection, global download/upload speed limits
(Settings, in KB/s, 0 = unlimited) plus per-torrent limits on each
torrent's card (both apply — the lower one wins), pause/resume, remove (keep files) or remove + delete
files, speeds/peers/ETA, copy magnet, open download folder, and settings for
seeding after a download finishes and for asking about file selection.

App state (your torrent list and settings) is stored in
`%AppData%\TorrentDownloader`. Delete that folder to reset the app; your
downloaded files are not touched.

Only download content you're allowed to have.

## Build from source

Requires Go 1.23+.

```powershell
# Windows (from this folder)
pip install Pillow
python tools/make_icon.py
go run github.com/akavel/rsrc@latest -ico icon.ico -manifest app.manifest -o rsrc_windows_amd64.syso
$env:GOOS="windows"; $env:GOARCH="amd64"; $env:CGO_ENABLED="0"
go build -trimpath -ldflags "-s -w -H=windowsgui" -o TorrentDownloader.exe .
```

The icon step is optional — without it the build still works, just with the
default Go icon.

The torrent engine is [anacrolix/torrent](https://github.com/anacrolix/torrent)
(MIT). The UI is embedded in the binary (`ui.html`).
