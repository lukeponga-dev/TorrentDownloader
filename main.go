// Torrent Downloader — a small, single-file Windows torrent client.
//
// Double-click the .exe and it opens a local web UI (127.0.0.1 only) in your
// browser. Paste magnet links or drop .torrent files to download them to your
// Downloads folder. State is kept in %AppData%\TorrentDownloader so downloads
// resume when you reopen the app.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

//go:embed ui.html
var uiHTML []byte

const version = "1.3.0"

// ---------- persisted state ----------

type entry struct {
	ID          string    `json:"id"` // infohash, hex
	Magnet      string    `json:"magnet,omitempty"`
	TorrentFile string    `json:"torrentFile,omitempty"` // copy kept in the app data dir
	Name        string    `json:"name,omitempty"`
	SaveDir     string    `json:"saveDir"`
	Paused      bool      `json:"paused"`
	AddedAt     time.Time `json:"addedAt"`
	// Deselected holds paths of files the user chose not to download.
	Deselected []string `json:"deselected,omitempty"`
	// AwaitingSelection is true while a new multi-file torrent waits for the
	// user to choose files and press Start.
	AwaitingSelection bool `json:"awaitingSelection,omitempty"`
	// Per-torrent speed limits in KB/s; 0 means no per-torrent limit
	// (the global limit in Settings still applies).
	DownloadLimitKBps int `json:"downloadLimitKBps,omitempty"`
	UploadLimitKBps   int `json:"uploadLimitKBps,omitempty"`
	// QueueOrder decides download-queue priority (lower goes first).
	QueueOrder int64 `json:"queueOrder,omitempty"`
	// ForceStart bypasses the download queue for this torrent.
	ForceStart bool `json:"forceStart,omitempty"`

	t           *torrent.Torrent `json:"-"`
	downLimiter *rate.Limiter    `json:"-"`
	upLimiter   *rate.Limiter    `json:"-"`
	queued      bool             `json:"-"`
	queuePos    int              `json:"-"`
	err         string           `json:"-"`
	downSpeed   float64          `json:"-"`
	upSpeed     float64          `json:"-"`
	lastDown    int64            `json:"-"`
	lastUp      int64            `json:"-"`
	lastSample  time.Time        `json:"-"`
}

type persistedState struct {
	SaveDir           string `json:"saveDir"`
	SeedAfterComplete bool   `json:"seedAfterComplete"`
	// Speed limits in KB/s; 0 means unlimited.
	DownloadLimitKBps int  `json:"downloadLimitKBps"`
	UploadLimitKBps   int  `json:"uploadLimitKBps"`
	AskFileSelection  bool `json:"askFileSelection"`
	// MaxActiveDownloads caps how many torrents download at once; the rest
	// wait in the queue. 0 means unlimited (queue off).
	MaxActiveDownloads int      `json:"maxActiveDownloads"`
	Entries            []*entry `json:"entries"`
}

// ---------- engine ----------

type engine struct {
	mu          sync.Mutex
	client      *torrent.Client
	dataDir     string // app data dir (state.json, saved .torrent files)
	state       persistedState
	downLimiter *rate.Limiter
	upLimiter   *rate.Limiter
}

// makeLimiter builds a rate limiter for a KB/s limit (0 = unlimited).
func makeLimiter(kbps int) *rate.Limiter {
	l := rate.NewLimiter(rate.Inf, 16<<20)
	applyLimit(l, kbps)
	return l
}

func applyLimit(l *rate.Limiter, kbps int) {
	if kbps <= 0 {
		l.SetLimit(rate.Inf)
		l.SetBurst(16 << 20)
		return
	}
	bytesPerSec := kbps * 1024
	burst := bytesPerSec
	if burst < 256<<10 {
		burst = 256 << 10
	}
	if burst > 4<<20 {
		burst = 4 << 20
	}
	l.SetBurst(burst)
	l.SetLimit(rate.Limit(bytesPerSec))
}

func defaultSaveDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, "Downloads", "Torrent Downloader")
}

func newEngine(dataDir, saveDirOverride string) (*engine, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "torrents"), 0o755); err != nil {
		return nil, err
	}
	e := &engine{dataDir: dataDir}
	e.state = persistedState{SaveDir: defaultSaveDir(), SeedAfterComplete: true, AskFileSelection: true, MaxActiveDownloads: 3}
	if b, err := os.ReadFile(e.statePath()); err == nil {
		_ = json.Unmarshal(b, &e.state)
	}
	if saveDirOverride != "" {
		e.state.SaveDir = saveDirOverride
	}
	if err := os.MkdirAll(e.state.SaveDir, 0o755); err != nil {
		return nil, fmt.Errorf("create download folder: %w", err)
	}

	e.downLimiter = makeLimiter(e.state.DownloadLimitKBps)
	e.upLimiter = makeLimiter(e.state.UploadLimitKBps)
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = e.state.SaveDir
	cfg.Seed = true
	cfg.DownloadRateLimiter = e.downLimiter
	cfg.UploadRateLimiter = e.upLimiter
	cfg.ListenPort = 0 // random free port; avoids clashing with other clients
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("start torrent client: %w", err)
	}
	e.client = cl

	// Give restored entries queue positions if they predate the queue.
	ordered := append([]*entry(nil), e.state.Entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].AddedAt.Before(ordered[j].AddedAt) })
	var nextOrder int64 = 1
	for _, en := range ordered {
		if en.QueueOrder >= nextOrder {
			nextOrder = en.QueueOrder + 1
		}
	}
	for _, en := range ordered {
		if en.QueueOrder == 0 {
			en.QueueOrder = nextOrder
			nextOrder++
		}
	}

	// Re-add everything from last time so downloads resume.
	for _, en := range e.state.Entries {
		if err := e.attach(en); err != nil {
			en.err = err.Error()
			log.Printf("restore %s: %v", en.ID, err)
		}
	}
	e.mu.Lock()
	e.applyQueueLocked()
	e.mu.Unlock()
	go e.sampler()
	return e, nil
}

func (e *engine) statePath() string { return filepath.Join(e.dataDir, "state.json") }

// saveLocked persists state. Caller must hold e.mu.
func (e *engine) saveLocked() {
	b, err := json.MarshalIndent(e.state, "", "  ")
	if err != nil {
		log.Printf("save state: %v", err)
		return
	}
	tmp := e.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		log.Printf("save state: %v", err)
		return
	}
	_ = os.Rename(tmp, e.statePath())
}

// attach adds an entry's torrent to the client and starts downloading
// (unless paused). Caller holds e.mu, except during startup.
func (e *engine) attach(en *entry) error {
	if err := os.MkdirAll(en.SaveDir, 0o755); err != nil {
		return err
	}
	var spec *torrent.TorrentSpec
	if en.TorrentFile != "" {
		f, err := os.Open(en.TorrentFile)
		if err != nil {
			return fmt.Errorf("saved .torrent file missing: %w", err)
		}
		defer f.Close()
		mi, err := metainfo.Load(f)
		if err != nil {
			return fmt.Errorf("read saved .torrent file: %w", err)
		}
		spec = torrent.TorrentSpecFromMetaInfo(mi)
	} else {
		var err error
		spec, err = torrent.TorrentSpecFromMagnetUri(en.Magnet)
		if err != nil {
			return fmt.Errorf("bad magnet link: %w", err)
		}
	}
	if len(spec.Trackers) == 0 {
		// Magnet links sometimes carry no trackers; DHT still works, but a few
		// well-known public trackers help find peers faster.
		for _, tr := range []string{
			"udp://tracker.opentrackr.org:1337/announce",
			"udp://open.tracker.cl:1337/announce",
			"udp://tracker.openbittorrent.com:6969/announce",
			"udp://exodus.desync.com:6969/announce",
		} {
			spec.Trackers = append(spec.Trackers, []string{tr})
		}
	}
	spec.Storage = storage.NewFile(en.SaveDir)
	t, _, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		return err
	}
	en.t = t
	en.err = ""
	en.downLimiter = makeLimiter(en.DownloadLimitKBps)
	en.upLimiter = makeLimiter(en.UploadLimitKBps)
	t.SetRateLimiters(en.downLimiter, en.upLimiter)
	en.lastDown, en.lastUp, en.lastSample = 0, 0, time.Now()
	if en.Paused || en.AwaitingSelection {
		t.DisallowDataDownload()
		t.DisallowDataUpload()
	}
	go func() {
		<-t.GotInfo()
		e.mu.Lock()
		if en.Name == "" {
			en.Name = t.Name()
		}
		// A single-file torrent needs no choosing; start it straight away.
		if en.AwaitingSelection && len(t.Files()) <= 1 {
			en.AwaitingSelection = false
			if !en.Paused {
				t.AllowDataDownload()
				t.AllowDataUpload()
			}
		}
		e.applySelectionLocked(en)
		e.applyQueueLocked()
		e.saveLocked()
		e.mu.Unlock()
	}()
	return nil
}

func (e *engine) findLocked(id string) *entry {
	for _, en := range e.state.Entries {
		if en.ID == id {
			return en
		}
	}
	return nil
}

// applySelectionLocked marks deselected files as not wanted and selected
// files as wanted. Caller must hold e.mu.
func (e *engine) applySelectionLocked(en *entry) {
	if en.t == nil || en.t.Info() == nil {
		return
	}
	deselected := make(map[string]bool, len(en.Deselected))
	for _, path := range en.Deselected {
		deselected[path] = true
	}
	for _, f := range en.t.Files() {
		if deselected[f.Path()] {
			f.Cancel()
		} else {
			f.Download()
		}
	}
}

// nextQueueOrderLocked returns a queue position after all existing ones.
func (e *engine) nextQueueOrderLocked() int64 {
	var max int64
	for _, en := range e.state.Entries {
		if en.QueueOrder > max {
			max = en.QueueOrder
		}
	}
	return max + 1
}

// isCompleteLocked reports whether the selected files are fully downloaded.
func (e *engine) isCompleteLocked(en *entry) bool {
	if en.t == nil || en.t.Info() == nil {
		return false
	}
	length, completed, _ := e.selectedTotals(en)
	return length > 0 && completed >= length
}

// applyQueueLocked decides which torrents may transfer data right now:
// paused / awaiting-selection torrents never do, completed torrents seed
// (subject to the seeding setting) without using a download slot, and
// incomplete torrents download only within MaxActiveDownloads, in queue
// order, unless force-started. Caller must hold e.mu.
func (e *engine) applyQueueLocked() {
	ordered := append([]*entry(nil), e.state.Entries...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].QueueOrder != ordered[j].QueueOrder {
			return ordered[i].QueueOrder < ordered[j].QueueOrder
		}
		return ordered[i].AddedAt.Before(ordered[j].AddedAt)
	})
	active := 0
	waiting := 0
	for _, en := range ordered {
		en.queued = false
		en.queuePos = 0
		if en.t == nil {
			continue
		}
		switch {
		case en.Paused || en.AwaitingSelection:
			en.t.DisallowDataDownload()
			en.t.DisallowDataUpload()
		case e.isCompleteLocked(en):
			en.t.AllowDataDownload()
			if e.state.SeedAfterComplete {
				en.t.AllowDataUpload()
			} else {
				en.t.DisallowDataUpload()
			}
		case en.t.Info() != nil && func() bool { l, _, _ := e.selectedTotals(en); return l == 0 }():
			// No files selected: nothing to download.
			en.t.DisallowDataDownload()
			if e.state.SeedAfterComplete {
				en.t.AllowDataUpload()
			} else {
				en.t.DisallowDataUpload()
			}
		case en.ForceStart || e.state.MaxActiveDownloads <= 0 || active < e.state.MaxActiveDownloads:
			if !en.ForceStart {
				active++
			}
			en.t.AllowDataDownload()
			en.t.AllowDataUpload()
		default:
			waiting++
			en.queued = true
			en.queuePos = waiting
			en.t.DisallowDataDownload()
			en.t.DisallowDataUpload()
		}
	}
}

// selectedTotals returns the combined size and completed bytes of the files
// the user chose to download. Caller must hold e.mu.
func (e *engine) selectedTotals(en *entry) (length, completed int64, count int) {
	if en.t == nil || en.t.Info() == nil {
		return 0, 0, 0
	}
	deselected := make(map[string]bool, len(en.Deselected))
	for _, path := range en.Deselected {
		deselected[path] = true
	}
	for _, f := range en.t.Files() {
		if deselected[f.Path()] {
			continue
		}
		count++
		length += f.Length()
		done := f.BytesCompleted()
		if done > f.Length() {
			done = f.Length()
		}
		completed += done
	}
	return length, completed, count
}

func normalizeMagnet(input string) (string, error) {
	s := strings.TrimSpace(input)
	if strings.HasPrefix(strings.ToLower(s), "magnet:?") {
		return s, nil
	}
	// Accept a bare infohash (40 hex chars or 32 base32 chars).
	if len(s) == 40 {
		if _, err := hex.DecodeString(s); err == nil {
			return "magnet:?xt=urn:btih:" + strings.ToLower(s), nil
		}
	}
	if len(s) == 32 {
		return "magnet:?xt=urn:btih:" + strings.ToUpper(s), nil
	}
	return "", fmt.Errorf("that doesn't look like a magnet link")
}

func (e *engine) addMagnet(input string) error {
	magnet, err := normalizeMagnet(input)
	if err != nil {
		return err
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(magnet)
	if err != nil {
		return fmt.Errorf("bad magnet link: %w", err)
	}
	id := spec.InfoHash.HexString()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.findLocked(id) != nil {
		return fmt.Errorf("that torrent is already in your list")
	}
	en := &entry{
		ID: id, Magnet: magnet, SaveDir: e.state.SaveDir, AddedAt: time.Now(),
		AwaitingSelection: e.state.AskFileSelection,
		QueueOrder:        e.nextQueueOrderLocked(),
	}
	if spec.DisplayName != "" {
		en.Name = spec.DisplayName
	}
	if err := e.attach(en); err != nil {
		return err
	}
	e.state.Entries = append(e.state.Entries, en)
	e.applyQueueLocked()
	e.saveLocked()
	return nil
}

func (e *engine) addTorrentFile(data []byte) error {
	mi, err := metainfo.Load(strings.NewReader(string(data)))
	if err != nil {
		return fmt.Errorf("that file isn't a valid .torrent file")
	}
	id := mi.HashInfoBytes().HexString()
	info, _ := mi.UnmarshalInfo()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.findLocked(id) != nil {
		return fmt.Errorf("that torrent is already in your list")
	}
	saved := filepath.Join(e.dataDir, "torrents", id+".torrent")
	if err := os.WriteFile(saved, data, 0o644); err != nil {
		return err
	}
	// Build a magnet too, so "Copy magnet" works for file torrents.
	magnet := "magnet:?xt=urn:btih:" + id
	if info.Name != "" {
		magnet += "&dn=" + url.QueryEscape(info.Name)
	}
	for _, tr := range mi.UpvertedAnnounceList().DistinctValues() {
		magnet += "&tr=" + url.QueryEscape(tr)
	}
	en := &entry{
		ID: id, Magnet: magnet, TorrentFile: saved,
		Name: info.Name, SaveDir: e.state.SaveDir, AddedAt: time.Now(),
		AwaitingSelection: e.state.AskFileSelection,
		QueueOrder:        e.nextQueueOrderLocked(),
	}
	if err := e.attach(en); err != nil {
		return err
	}
	e.state.Entries = append(e.state.Entries, en)
	e.applyQueueLocked()
	e.saveLocked()
	return nil
}

// sampler updates per-torrent speeds once a second and enforces the
// seed-after-complete setting.
func (e *engine) sampler() {
	for {
		time.Sleep(time.Second)
		e.mu.Lock()
		now := time.Now()
		for _, en := range e.state.Entries {
			if en.t == nil {
				continue
			}
			st := en.t.Stats()
			dt := now.Sub(en.lastSample).Seconds()
			if dt > 0 {
				en.downSpeed = float64(st.BytesReadData.Int64()-en.lastDown) / dt
				en.upSpeed = float64(st.BytesWrittenData.Int64()-en.lastUp) / dt
				if en.downSpeed < 0 {
					en.downSpeed = 0
				}
				if en.upSpeed < 0 {
					en.upSpeed = 0
				}
			}
			en.lastDown, en.lastUp, en.lastSample = st.BytesReadData.Int64(), st.BytesWrittenData.Int64(), now

		}
		// Completing a torrent frees its slot for the next in queue.
		e.applyQueueLocked()
		e.mu.Unlock()
	}
}

func (e *engine) action(act, id string, deselected []string, downLimit, upLimit *int) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	en := e.findLocked(id)
	if en == nil {
		return nil, fmt.Errorf("torrent not found")
	}
	switch act {
	case "pause":
		en.Paused = true
		en.ForceStart = false
		if en.t != nil {
			en.t.DisallowDataDownload()
			en.t.DisallowDataUpload()
		}
		en.downSpeed, en.upSpeed = 0, 0
	case "resume":
		en.Paused = false
		if en.t == nil {
			if err := e.attach(en); err != nil {
				return nil, err
			}
		} else if !en.AwaitingSelection {
			en.t.AllowDataDownload()
			en.t.AllowDataUpload()
		}
	case "start":
		// User confirmed the file selection.
		en.AwaitingSelection = false
		if en.t != nil {
			e.applySelectionLocked(en)
			if !en.Paused {
				en.t.AllowDataDownload()
				en.t.AllowDataUpload()
			}
		}
	case "set-files":
		if len(deselected) > 10000 {
			return nil, fmt.Errorf("too many files")
		}
		seen := make(map[string]bool, len(deselected))
		en.Deselected = en.Deselected[:0]
		for _, path := range deselected {
			if path != "" && !seen[path] {
				seen[path] = true
				en.Deselected = append(en.Deselected, path)
			}
		}
		e.applySelectionLocked(en)
	case "force-toggle":
		en.ForceStart = !en.ForceStart
		if en.ForceStart {
			en.Paused = false
			en.AwaitingSelection = false
			if en.t == nil {
				if err := e.attach(en); err != nil {
					return nil, err
				}
			} else {
				e.applySelectionLocked(en)
			}
		}
	case "move-up", "move-down":
		ordered := append([]*entry(nil), e.state.Entries...)
		sort.Slice(ordered, func(i, j int) bool {
			if ordered[i].QueueOrder != ordered[j].QueueOrder {
				return ordered[i].QueueOrder < ordered[j].QueueOrder
			}
			return ordered[i].AddedAt.Before(ordered[j].AddedAt)
		})
		for i, other := range ordered {
			if other != en {
				continue
			}
			j := i - 1
			if act == "move-down" {
				j = i + 1
			}
			if j >= 0 && j < len(ordered) {
				en.QueueOrder, ordered[j].QueueOrder = ordered[j].QueueOrder, en.QueueOrder
			}
			break
		}
	case "set-limits":
		for _, lim := range []*int{downLimit, upLimit} {
			if lim != nil && (*lim < 0 || *lim > 10000000) {
				return nil, fmt.Errorf("speed limits must be between 0 and 10000000 KB/s")
			}
		}
		if downLimit != nil {
			en.DownloadLimitKBps = *downLimit
			if en.downLimiter != nil {
				applyLimit(en.downLimiter, en.DownloadLimitKBps)
			}
		}
		if upLimit != nil {
			en.UploadLimitKBps = *upLimit
			if en.upLimiter != nil {
				applyLimit(en.upLimiter, en.UploadLimitKBps)
			}
		}
	case "copy":
		return map[string]any{"magnet": en.Magnet}, nil
	case "open":
		if err := os.MkdirAll(en.SaveDir, 0o755); err != nil {
			return nil, err
		}
		return nil, openFolder(en.SaveDir)
	case "remove", "delete":
		if act == "delete" && (en.t == nil || en.t.Info() == nil) {
			return nil, fmt.Errorf("metadata hasn't arrived yet, so I don't know which files to delete — use Remove instead")
		}
		var files []string
		if act == "delete" {
			for _, f := range en.t.Files() {
				files = append(files, f.Path())
			}
		}
		if en.t != nil {
			en.t.Drop()
			en.t = nil
		}
		// Remove from state.
		kept := e.state.Entries[:0]
		for _, other := range e.state.Entries {
			if other != en {
				kept = append(kept, other)
			}
		}
		e.state.Entries = kept
		if en.TorrentFile != "" {
			_ = os.Remove(en.TorrentFile)
		}
		e.saveLocked()
		if act == "delete" {
			// Give the client a moment to release file handles (Windows).
			time.Sleep(300 * time.Millisecond)
			for _, rel := range files {
				deleteWithin(en.SaveDir, rel)
			}
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, fmt.Errorf("unknown action")
	}
	e.applyQueueLocked()
	e.saveLocked()
	return map[string]any{"ok": true}, nil
}

// deleteWithin removes saveDir/rel and prunes now-empty parent folders,
// refusing anything that would escape saveDir.
func deleteWithin(saveDir, rel string) {
	base, err := filepath.Abs(saveDir)
	if err != nil {
		return
	}
	target, err := filepath.Abs(filepath.Join(base, filepath.FromSlash(rel)))
	if err != nil || (target != base && !strings.HasPrefix(target, base+string(os.PathSeparator))) {
		log.Printf("refusing to delete outside download folder: %s", rel)
		return
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		log.Printf("delete %s: %v", target, err)
	}
	for dir := filepath.Dir(target); dir != base && strings.HasPrefix(dir, base+string(os.PathSeparator)); dir = filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil {
			break // not empty
		}
	}
}

// ---------- API views ----------

type fileView struct {
	Path      string `json:"path"`
	Length    int64  `json:"length"`
	Completed int64  `json:"completed"`
	Selected  bool   `json:"selected"`
}

type torrentView struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Status            string     `json:"status"`
	StatusLabel       string     `json:"statusLabel"`
	Paused            bool       `json:"paused"`
	AwaitingSelection bool       `json:"awaitingSelection"`
	Length            int64      `json:"length"`
	Completed         int64      `json:"completed"`
	SelectedLength    int64      `json:"selectedLength"`
	SelectedCompleted int64      `json:"selectedCompleted"`
	DownloadLimitKBps int        `json:"downloadLimitKBps"`
	UploadLimitKBps   int        `json:"uploadLimitKBps"`
	Queued            bool       `json:"queued"`
	QueuePosition     int        `json:"queuePosition"`
	ForceStart        bool       `json:"forceStart"`
	DownSpeed         float64    `json:"downSpeed"`
	UpSpeed           float64    `json:"upSpeed"`
	Peers             int        `json:"peers"`
	Uploaded          int64      `json:"uploaded"`
	Error             string     `json:"error,omitempty"`
	Files             []fileView `json:"files"`
}

func (e *engine) view() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	views := make([]torrentView, 0, len(e.state.Entries))
	var totDown, totUp float64
	entries := append([]*entry(nil), e.state.Entries...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].AddedAt.After(entries[j].AddedAt) })
	for _, en := range entries {
		v := torrentView{ID: en.ID, Name: en.Name, Paused: en.Paused,
			AwaitingSelection: en.AwaitingSelection, Error: en.err, Files: []fileView{},
			DownloadLimitKBps: en.DownloadLimitKBps, UploadLimitKBps: en.UploadLimitKBps,
			Queued: en.queued, QueuePosition: en.queuePos, ForceStart: en.ForceStart}
		deselected := make(map[string]bool, len(en.Deselected))
		for _, path := range en.Deselected {
			deselected[path] = true
		}
		if en.t != nil {
			if v.Name == "" {
				v.Name = en.t.Name()
			}
			st := en.t.Stats()
			v.Peers = st.ActivePeers
			v.Uploaded = st.BytesWrittenData.Int64()
			v.DownSpeed, v.UpSpeed = en.downSpeed, en.upSpeed
			if en.t.Info() != nil {
				v.Length = en.t.Length()
				v.Completed = en.t.BytesCompleted()
				v.SelectedLength, v.SelectedCompleted, _ = e.selectedTotals(en)
				for _, f := range en.t.Files() {
					v.Files = append(v.Files, fileView{
						Path: f.Path(), Length: f.Length(),
						Completed: f.BytesCompleted(), Selected: !deselected[f.Path()],
					})
				}
			}
		}
		switch {
		case en.err != "" && en.t == nil:
			v.Status, v.StatusLabel = "error", "Error"
		case en.Paused:
			v.Status, v.StatusLabel = "paused", "Paused"
		case en.t == nil || en.t.Info() == nil:
			v.Status, v.StatusLabel = "metadata", "Fetching metadata"
		case en.AwaitingSelection:
			v.Status, v.StatusLabel = "selecting", "Choose files"
		case en.queued:
			v.Status = "queued"
			v.StatusLabel = fmt.Sprintf("Queued #%d", en.queuePos)
		case v.SelectedLength == 0:
			v.Status, v.StatusLabel = "paused", "No files selected"
		case v.SelectedCompleted >= v.SelectedLength && e.state.SeedAfterComplete:
			v.Status, v.StatusLabel = "seeding", "Seeding"
		case v.SelectedCompleted >= v.SelectedLength:
			v.Status, v.StatusLabel = "complete", "Complete"
		default:
			v.Status, v.StatusLabel = "downloading", "Downloading"
		}
		if en.Paused || en.AwaitingSelection || en.queued {
			v.DownSpeed, v.UpSpeed = 0, 0
		}
		totDown += v.DownSpeed
		totUp += v.UpSpeed
		views = append(views, v)
	}
	return map[string]any{
		"torrents":           views,
		"saveDir":            e.state.SaveDir,
		"seedAfterComplete":  e.state.SeedAfterComplete,
		"downloadLimitKBps":  e.state.DownloadLimitKBps,
		"uploadLimitKBps":    e.state.UploadLimitKBps,
		"askFileSelection":   e.state.AskFileSelection,
		"maxActiveDownloads": e.state.MaxActiveDownloads,
		"totalDown":          totDown,
		"totalUp":            totUp,
		"version":            version,
	}
}

type settingsUpdate struct {
	SaveDir            *string `json:"saveDir"`
	SeedAfterComplete  *bool   `json:"seedAfterComplete"`
	DownloadLimitKBps  *int    `json:"downloadLimitKBps"`
	UploadLimitKBps    *int    `json:"uploadLimitKBps"`
	AskFileSelection   *bool   `json:"askFileSelection"`
	MaxActiveDownloads *int    `json:"maxActiveDownloads"`
}

func (e *engine) updateSettings(u settingsUpdate) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if u.SaveDir != nil && strings.TrimSpace(*u.SaveDir) != "" {
		dir := strings.TrimSpace(*u.SaveDir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("can't use that folder: %w", err)
		}
		e.state.SaveDir = dir
	}
	if u.DownloadLimitKBps != nil {
		if *u.DownloadLimitKBps < 0 || *u.DownloadLimitKBps > 10000000 {
			return fmt.Errorf("download limit must be between 0 and 10000000 KB/s")
		}
		e.state.DownloadLimitKBps = *u.DownloadLimitKBps
		applyLimit(e.downLimiter, e.state.DownloadLimitKBps)
	}
	if u.UploadLimitKBps != nil {
		if *u.UploadLimitKBps < 0 || *u.UploadLimitKBps > 10000000 {
			return fmt.Errorf("upload limit must be between 0 and 10000000 KB/s")
		}
		e.state.UploadLimitKBps = *u.UploadLimitKBps
		applyLimit(e.upLimiter, e.state.UploadLimitKBps)
	}
	if u.AskFileSelection != nil {
		e.state.AskFileSelection = *u.AskFileSelection
	}
	if u.MaxActiveDownloads != nil {
		if *u.MaxActiveDownloads < 0 || *u.MaxActiveDownloads > 1000 {
			return fmt.Errorf("max active downloads must be between 0 and 1000")
		}
		e.state.MaxActiveDownloads = *u.MaxActiveDownloads
	}
	if u.SeedAfterComplete != nil {
		e.state.SeedAfterComplete = *u.SeedAfterComplete
	}
	e.applyQueueLocked()
	e.saveLocked()
	return nil
}

// ---------- HTTP server ----------

type server struct {
	e     *engine
	token string
}

func (s *server) authorized(r *http.Request) bool {
	got := r.Header.Get("X-Token")
	if got == "" {
		if c, err := r.Cookie("td_token"); err == nil {
			got = c.Value
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if q := r.URL.Query().Get("token"); q != "" &&
			subtle.ConstantTimeCompare([]byte(q), []byte(s.token)) == 1 {
			http.SetCookie(w, &http.Cookie{
				Name: "td_token", Value: s.token, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteStrictMode,
			})
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	api := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.authorized(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "open the app from its .exe so it can sign you in"})
				return
			}
			fn(w, r)
		})
	}

	api("/api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.e.view())
	})
	api("/api/add-magnet", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Magnet string `json:"magnet"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
			return
		}
		if err := s.e.addMagnet(body.Magnet); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	api("/api/add-file", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "couldn't read that upload"})
			return
		}
		file, _, err := r.FormFile("torrent")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no .torrent file received"})
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 32<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "couldn't read that file"})
			return
		}
		if err := s.e.addTorrentFile(data); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	api("/api/action", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action            string   `json:"action"`
			ID                string   `json:"id"`
			Deselected        []string `json:"deselected"`
			DownloadLimitKBps *int     `json:"downloadLimitKBps"`
			UploadLimitKBps   *int     `json:"uploadLimitKBps"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
			return
		}
		res, err := s.e.action(body.Action, body.ID, body.Deselected, body.DownloadLimitKBps, body.UploadLimitKBps)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	api("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		var body settingsUpdate
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
			return
		}
		if err := s.e.updateSettings(body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	api("/api/open-folder", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body)
		path := strings.TrimSpace(body.Path)
		if path == "" {
			path = s.e.view()["saveDir"].(string)
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := openFolder(path); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

func main() {
	port := flag.Int("port", 8734, "local UI port (tries the next few if busy)")
	noBrowser := flag.Bool("no-browser", false, "don't open the browser on start")
	dataDirFlag := flag.String("data-dir", "", "app data directory (default: per-user config dir)")
	downloadDir := flag.String("download-dir", "", "download folder override")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("Torrent Downloader", version)
		return
	}

	dataDir := *dataDirFlag
	if dataDir == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			fatal("Couldn't find your user config folder: " + err.Error())
		}
		dataDir = filepath.Join(cfgDir, "TorrentDownloader")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		fatal("Couldn't create the app data folder: " + err.Error())
	}
	if logFile, err := os.OpenFile(filepath.Join(dataDir, "app.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, logFile))
	}

	eng, err := newEngine(dataDir, *downloadDir)
	if err != nil {
		fatal("Couldn't start Torrent Downloader: " + err.Error())
	}

	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		fatal(err.Error())
	}
	srv := &server{e: eng, token: hex.EncodeToString(tokenBytes)}

	var ln net.Listener
	for p := *port; p < *port+10; p++ {
		ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			break
		}
	}
	if ln == nil {
		fatal(fmt.Sprintf("Couldn't open a local port near %d. Is Torrent Downloader already running?", *port))
	}
	appURL := fmt.Sprintf("http://%s/?token=%s", ln.Addr().String(), srv.token)
	log.Printf("Torrent Downloader %s running at http://%s", version, ln.Addr().String())
	fmt.Printf("Torrent Downloader is running.\nOpen: %s\nClose this window to stop it.\n", appURL)
	if !*noBrowser {
		_ = openBrowser(appURL)
	}
	if err := http.Serve(ln, srv.handler()); err != nil {
		fatal(err.Error())
	}
}
