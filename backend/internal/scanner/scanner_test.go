package scanner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/drives"
	"github.com/nianzhibai/91/backend/internal/tagging"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openTestCatalog(t *testing.T) (*catalog.Catalog, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "catalog.db")
	cat, err := catalog.Open(path)
	must(t, err)
	t.Cleanup(func() { _ = cat.Close() })
	return cat, path
}

type fakeSource struct {
	kind, id       string
	entries        map[string][]drives.Entry
	flat           []drives.Entry
	errors         map[string]error
	errorSequences map[string][]error
	listCalls      map[string]int
	order          []string
	beforeList     func(context.Context, string) error
}

func (s *fakeSource) Kind() string {
	if s.kind != "" {
		return s.kind
	}
	return "fake"
}
func (s *fakeSource) ID() string {
	if s.id != "" {
		return s.id
	}
	return "drive"
}
func (s *fakeSource) RootID() string { return "root" }
func (s *fakeSource) List(ctx context.Context, dirID string) ([]drives.Entry, error) {
	s.order = append(s.order, dirID)
	if s.beforeList != nil {
		if err := s.beforeList(ctx, dirID); err != nil {
			return nil, err
		}
	}
	if s.listCalls != nil {
		s.listCalls[dirID]++
	}
	if seq := s.errorSequences[dirID]; len(seq) > 0 {
		err := seq[0]
		s.errorSequences[dirID] = seq[1:]
		if err != nil {
			return nil, err
		}
	}
	if err := s.errors[dirID]; err != nil {
		return nil, err
	}
	if s.entries != nil {
		return s.entries[dirID], nil
	}
	return s.flat, nil
}

type namedFakeSource struct {
	*fakeSource
	name      string
	nameErr   error
	nameCalls []string
}

func (s *namedFakeSource) DirectoryName(_ context.Context, dirID string) (string, error) {
	s.nameCalls = append(s.nameCalls, dirID)
	return s.name, s.nameErr
}

type concurrentScanSource struct {
	id      string
	entries []drives.Entry
	started chan<- string
	release <-chan struct{}
}

func (s *concurrentScanSource) ID() string     { return s.id }
func (s *concurrentScanSource) Kind() string   { return "fake" }
func (s *concurrentScanSource) RootID() string { return "root" }
func (s *concurrentScanSource) List(ctx context.Context, _ string) ([]drives.Entry, error) {
	s.started <- s.id
	select {
	case <-s.release:
		return s.entries, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestScanAdmissionFiltersMetadataAndSeenSets(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	src := &fakeSource{entries: map[string][]drives.Entry{
		"root": {
			{ID: "previews-dir", Name: "previews", IsDir: true},
			{ID: "file-1", Name: "HND-970.mp4", Size: 123, ModTime: now, ThumbnailURL: "https://thumb.example/clip.jpg"},
			{ID: "fid/with space", Name: "[4K] 标题 - 某作者.mp4", Size: 125, ModTime: now},
			{ID: "note", Name: "notes.txt", Size: 123},
			{ID: "empty-video", Name: "empty.mp4", Size: 0},
		},
		"previews-dir": {{ID: "user-video", ParentID: "previews-dir", Name: "天气晴朗-小白.mp4", Size: 456}},
	}}
	res, err := New(cat, src, []string{".mp4"}, nil, nil).Scan(ctx, "")
	must(t, err)
	if res.Stats.Scanned != 3 || res.Stats.Added != 3 || res.Stats.Errors != 0 {
		t.Fatalf("stats = %+v", res.Stats)
	}
	if _, excluded := res.Snapshot.ExcludedDirIDs["previews-dir"]; excluded {
		t.Fatal("ordinary previews dir policy-excluded")
	}
	for _, id := range []string{"file-1", "fid/with space", "user-video", "empty-video"} {
		if _, ok := res.Stats.SeenFileIDs[id]; !ok {
			t.Fatalf("SeenFileIDs missing %q", id)
		}
	}
	if _, ok := res.Stats.SeenFileIDs["note"]; ok {
		t.Fatal("non-video entered SeenFileIDs")
	}
	if _, ok := res.Stats.EnumeratedDirIDs["previews-dir"]; !ok {
		t.Fatal("EnumeratedDirIDs missing previews-dir")
	}
	if _, err := cat.GetVideo(ctx, "fake-drive-empty-video"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("zero-size video inserted: %v", err)
	}
	if v, err := cat.GetVideo(ctx, "fake-drive-file-1"); err != nil || v.ThumbnailURL != "" || v.Title != "HND-970" || v.Author != "" {
		t.Fatalf("file-1 = %+v err=%v", v, err)
	}
	if v, err := cat.GetVideo(ctx, "fake-drive-b64_ZmlkL3dpdGggc3BhY2U"); err != nil || strings.Contains(v.ID, "/") || v.FileID != "fid/with space" || v.Title != "[4K] 标题 - 某作者" || v.Author != "" {
		t.Fatalf("unsafe video = %+v err=%v", v, err)
	}
	if v, err := cat.GetVideo(ctx, "fake-drive-user-video"); err != nil || v.Title != "天气晴朗-小白" || v.Author != "" {
		t.Fatalf("nested video = %+v err=%v", v, err)
	}
}

func TestRescanSyncsExistingVideoMetadataAndDirectory(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	now := time.Now()
	must(t, cat.UpsertVideo(ctx, &catalog.Video{
		ID: "fake-drive-file-1", DriveID: "drive", FileID: "file-1", FileName: "old.mp4", Title: "old",
		Author: "Old Author", ParentID: "old-dir", DirName: "Old", PreviewStatus: "pending", PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	must(t, cat.UpsertVideo(ctx, &catalog.Video{
		ID: "scriptcrawler-crawler-memojav-DASS-984", DriveID: "drive", FileID: "remote-file",
		FileName: "Long-DASS-984.mp4", Title: "Untruncated", Author: "Haduki Honami", Size: 123, PublishedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	src := &fakeSource{entries: map[string][]drives.Entry{
		"root":    {{ID: "new-dir", Name: "New Series", IsDir: true}, {ID: "remote-file", Name: "Renamed-DASS-984.mp4", Size: 123}},
		"new-dir": {{ID: "file-1", ParentID: "stale-parent", Name: "[4K] renamed.mp4", Size: 123, ModTime: now, ThumbnailURL: "https://thumb.example/x.jpg"}},
	}}
	stats, err := New(cat, src, []string{".mp4"}, nil, nil).Run(ctx, "")
	if err != nil || stats.Added != 0 {
		t.Fatalf("rescan = %+v err=%v", stats, err)
	}
	if v, err := cat.GetVideo(ctx, "fake-drive-file-1"); err != nil || v.FileName != "[4K] renamed.mp4" || v.Title != "[4K] renamed" ||
		v.Author != "Old Author" || v.ThumbnailURL != "" || v.ParentID != "new-dir" || v.DirName != "New Series" || !slices.Equal(v.AncestorDirIDs, []string{"root", "new-dir"}) {
		t.Fatalf("resynced = %+v err=%v", v, err)
	}
	if c, err := cat.GetVideo(ctx, "scriptcrawler-crawler-memojav-DASS-984"); err != nil || c.Title != "Renamed-DASS-984" || c.Author != "Haduki Honami" {
		t.Fatalf("migrated crawler = %+v err=%v", c, err)
	}
	if _, err := cat.GetVideo(ctx, "fake-drive-remote-file"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("duplicate row created for migrated crawler: %v", err)
	}
}

func TestScanDirectoryTagMatchingAndMoves(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	for _, label := range []string{"旅行", "工作", "视频库", "AV"} {
		_, err := cat.EnsureTag(ctx, label, "user")
		must(t, err)
	}
	tags, _ := cat.ListTags(ctx)
	for _, tag := range tags {
		if tag.Label == "AV" {
			_, err := cat.UpdateTag(ctx, tag.ID, tagging.Rule{MatchAVCode: true, AVCodePrefixes: []string{"SSNI"}})
			must(t, err)
		}
	}
	src := &namedFakeSource{
		name: "视频库",
		fakeSource: &fakeSource{entries: map[string][]drives.Entry{
			"root":  {{ID: "cat", Name: "旅行", IsDir: true}, {ID: "other", Name: "sunny", IsDir: true}, {ID: "av", Name: "SSNI-001", IsDir: true}, {ID: "root-v", Name: "r.mp4", Size: 10}},
			"cat":   {{ID: "year", Name: "2026年", IsDir: true}},
			"year":  {{ID: "clip", Name: "clip.mp4", Size: 20}, {ID: "manual", Name: "manual.mp4", Size: 30}},
			"other": {{ID: "o", Name: "o.mp4", Size: 40}},
			"av":    {{ID: "av-clip", Name: "av.mp4", Size: 50}},
		}},
	}
	sc := New(cat, src, []string{".mp4"}, nil, nil)
	scan := func() {
		t.Helper()
		if res, err := sc.Scan(ctx, ""); err != nil || len(res.Issues) != 0 {
			t.Fatalf("scan: %v %v", err, res.Issues)
		}
	}
	assertVideo := func(fileID, dirName string, names, wantTags []string) {
		t.Helper()
		v, err := cat.GetVideo(ctx, "fake-drive-"+fileID)
		must(t, err)
		slices.Sort(v.Tags)
		slices.Sort(wantTags)
		if v.DirName != dirName || !reflect.DeepEqual(v.AncestorDirNames, names) || !slices.Equal(v.Tags, wantTags) {
			t.Fatalf("%s = dir:%q names:%v tags:%v, want %q/%v/%v", fileID, v.DirName, v.AncestorDirNames, v.Tags, dirName, names, wantTags)
		}
	}

	scan()
	assertVideo("clip", "2026年", []string{"视频库", "旅行", "2026年"}, []string{"视频库", "旅行"})
	assertVideo("root-v", "视频库", []string{"视频库"}, []string{"视频库"})
	assertVideo("o", "sunny", []string{"视频库", "sunny"}, []string{"视频库"})
	assertVideo("av-clip", "SSNI-001", []string{"视频库", "SSNI-001"}, []string{"AV", "视频库"})
	if meta, err := cat.ListVideoTagMetadata(ctx, []string{"fake-drive-clip"}); err != nil || meta["fake-drive-clip"]["旅行"].Evidence != "上级目录:旅行" {
		t.Fatalf("ancestor evidence = %#v err=%v", meta, err)
	}
	if !slices.Equal(src.nameCalls, []string{"root"}) {
		t.Fatalf("DirectoryName calls = %v", src.nameCalls)
	}
	must(t, cat.SetManualVideoTags(ctx, "fake-drive-manual", []string{"旅行"}))

	src.entries["root"][0].Name = "工作"
	scan()
	assertVideo("clip", "2026年", []string{"视频库", "工作", "2026年"}, []string{"视频库", "工作"})
	assertVideo("manual", "2026年", []string{"视频库", "工作", "2026年"}, []string{"旅行"})

	src.entries["root"] = append(src.entries["root"], src.entries["year"][0])
	src.entries["year"] = src.entries["year"][1:]
	scan()
	assertVideo("clip", "视频库", []string{"视频库"}, []string{"视频库"})
}

func TestDiscoverDirectoryNamesRootFallbackAndAncestors(t *testing.T) {
	named := &namedFakeSource{
		name:       "旅行",
		fakeSource: &fakeSource{entries: map[string][]drives.Entry{"selected": {{ID: "year", Name: "2026年", IsDir: true}}, "year": {{ID: "c", Name: "c.mp4", Size: 100}}}},
	}
	snap, _, err := New(nil, named, []string{".mp4"}, nil, nil).Discover(context.Background(), "selected")
	if err != nil || !slices.Equal(named.nameCalls, []string{"selected"}) || len(snap.Files) != 1 ||
		!slices.Equal(snap.Files[0].AncestorDirIDs, []string{"selected", "year"}) || !slices.Equal(snap.Files[0].AncestorDirNames, []string{"旅行", "2026年"}) {
		t.Fatalf("named root = calls:%v files:%+v err=%v", named.nameCalls, snap.Files, err)
	}
	for _, metaErr := range []error{drives.ErrNotSupported, errors.New("unavailable")} {
		fb := &namedFakeSource{
			nameErr:    metaErr,
			fakeSource: &fakeSource{entries: map[string][]drives.Entry{"root": {{ID: "p", Name: "旅行", IsDir: true}}, "p": {{ID: "c", Name: "c.mp4", Size: 100}}}},
		}
		snap, _, err := New(nil, fb, []string{".mp4"}, nil, nil).Discover(context.Background(), "")
		if err != nil || !snap.Complete() || !slices.Equal(snap.Files[0].AncestorDirNames, []string{"", "旅行"}) {
			t.Fatalf("fallback (%v) = %+v err=%v", metaErr, snap, err)
		}
	}
}

func TestScanSkipDirIDsDeepTreeAndTwoPhaseReconcile(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	entries := map[string][]drives.Entry{
		"root":        {{ID: "skip-dir", Name: "Skip", IsDir: true}, {ID: "d1", Name: "L1", IsDir: true}},
		"skip-dir":    {{ID: "skip-file", Name: "s.mp4", Size: 10}, {ID: "nested-skip", Name: "N", IsDir: true}},
		"nested-skip": {{ID: "nested-file", Name: "n.mp4", Size: 10}},
	}
	for i := 1; i < 7; i++ {
		entries[fmt.Sprintf("d%d", i)] = []drives.Entry{{ID: fmt.Sprintf("d%d", i+1), Name: fmt.Sprintf("L%d", i+1), IsDir: true}}
	}
	entries["d7"] = []drives.Entry{{ID: "deep-file", ParentID: "d7", Name: "deep.mp4", Size: 10}}

	sc := New(cat, &fakeSource{kind: "p115", id: "115", entries: entries}, []string{".mp4"}, []string{"skip-dir"}, nil)
	snap, stats, err := sc.Discover(ctx, "")
	if err != nil || !snap.Complete() || !snap.PresenceAuthoritative() || stats.Scanned != 1 || len(snap.Files) != 1 {
		t.Fatalf("discover = %+v %+v err=%v", stats, snap, err)
	}
	if _, visited := snap.EnumeratedDirIDs["skip-dir"]; visited {
		t.Fatal("visited skipped dir")
	}
	if _, visited := snap.EnumeratedDirIDs["nested-skip"]; visited {
		t.Fatal("descended under skipped dir")
	}
	if _, err := cat.GetVideo(ctx, "p115-115-deep-file"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("Discover wrote catalog before Reconcile: %v", err)
	}
	res, err := sc.Reconcile(ctx, snap)
	if err != nil || res.Stats.Added != 1 {
		t.Fatalf("reconcile = %+v err=%v", res, err)
	}
	if _, err := cat.GetVideo(ctx, "p115-115-deep-file"); err != nil {
		t.Fatalf("deep leaf missing: %v", err)
	}
	if _, err := cat.GetVideo(ctx, "p115-115-skip-file"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("skipped video admitted: %v", err)
	}
}

func TestRunStopsWhenContextCanceledDuringFileLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cat, _ := openTestCatalog(t)
	src := &fakeSource{flat: []drives.Entry{
		{ID: "file-1", Name: "one.mp4", Size: 123}, {ID: "file-2", Name: "two.mp4", Size: 123}, {ID: "file-3", Name: "three.mp4", Size: 123},
	}}
	callbacks := 0
	stats, err := New(cat, src, []string{".mp4"}, nil, func(*catalog.Video) { callbacks++; cancel() }).Run(ctx, "")
	if !errors.Is(err, context.Canceled) || stats.Added != 1 || callbacks != 1 {
		t.Fatalf("canceled = %+v callbacks=%d err=%v", stats, callbacks, err)
	}
	if _, err := cat.GetVideo(context.Background(), "fake-drive-file-1"); err != nil {
		t.Fatalf("first video missing: %v", err)
	}
	if _, err := cat.GetVideo(context.Background(), "fake-drive-file-2"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second video persisted after cancel: %v", err)
	}
}

func TestScanDeduplicatesExactHashAndHidesProvisionalCopies(t *testing.T) {
	ctx := context.Background()
	cat, _ := openTestCatalog(t)
	src := &fakeSource{flat: []drives.Entry{
		{ID: "h1", Name: "first.mp4", Size: 123, Hash: "same"}, {ID: "h2", Name: "second.mp4", Size: 123, Hash: "same"},
		{ID: "n1", Name: "dup.mp4", Size: 123}, {ID: "n2", Name: "dup.mp4", Size: 123}, {ID: "n3", Name: "dup.mp4", Size: 456},
	}}
	var added []string
	stats, err := New(cat, src, []string{".mp4"}, nil, func(v *catalog.Video) { added = append(added, v.ID) }).Run(ctx, "")
	if err != nil || stats.Added != 4 || !slices.Equal(added, []string{"fake-drive-h1", "fake-drive-n1", "fake-drive-n2", "fake-drive-n3"}) {
		t.Fatalf("added = %d %v err=%v", stats.Added, added, err)
	}
	listed, _, err := cat.ListVideos(ctx, catalog.ListParams{PageSize: 10, SkipTotal: true})
	must(t, err)
	var ids []string
	for _, v := range listed {
		ids = append(ids, v.ID)
	}
	slices.Sort(ids)
	if want := []string{"fake-drive-h1", "fake-drive-n1", "fake-drive-n3"}; !slices.Equal(ids, want) {
		t.Fatalf("listed = %v, want %v", ids, want)
	}
}

func TestConcurrentScansAdmitAndDispatchEachSharedVideoOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cat, _ := openTestCatalog(t)
	const scanCount = 4
	started, release := make(chan string, scanCount), make(chan struct{})
	type outcome struct {
		result Result
		err    error
	}
	finished := make(chan outcome, scanCount)
	var callbacks atomic.Int32
	for i := range scanCount {
		src := &concurrentScanSource{
			id: fmt.Sprintf("drive-%d", i), started: started, release: release,
			entries: []drives.Entry{
				{ID: "hash-copy", Name: fmt.Sprintf("r-%d.mp4", i), Hash: "shared", Size: 123},
				{ID: "name-copy", Name: "shared-name.mp4", Size: 456},
				{ID: "unique", Name: fmt.Sprintf("u-%d.mp4", i), Size: 789},
			},
		}
		go func() {
			res, err := New(cat, src, []string{".mp4"}, nil, func(*catalog.Video) { callbacks.Add(1) }).Scan(ctx, "root")
			finished <- outcome{res, err}
		}()
	}
	for range scanCount {
		<-started
	}
	close(release)
	added, dups, gen := 0, 0, 0
	for range scanCount {
		got := <-finished
		if got.err != nil || len(got.result.Issues) != 0 || got.result.Stats.Scanned != 3 {
			t.Fatalf("scan = %+v err=%v", got.result, got.err)
		}
		added += got.result.Stats.Added
		dups += got.result.Duplicates
		gen += len(got.result.NewVideos)
	}
	wantNew := 2*scanCount + 1
	if added != wantNew || gen != wantNew || int(callbacks.Load()) != wantNew || dups != scanCount-1 {
		t.Fatalf("added=%d gen=%d cb=%d dups=%d, want %d/%d/%d/%d", added, gen, callbacks.Load(), dups, wantNew, wantNew, wantNew, scanCount-1)
	}
	stored := 0
	for i := range scanCount {
		vs, err := cat.ListVideosByDrive(ctx, fmt.Sprintf("drive-%d", i))
		must(t, err)
		stored += len(vs)
	}
	if stored != wantNew {
		t.Fatalf("stored=%d, want %d", stored, wantNew)
	}
}

func TestConcurrentScansPreserveTagsWithMetadataWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cat, _ := openTestCatalog(t)
	const label, scanCount, filesPerScan = "scan-keyword", 6, 20
	_, err := cat.EnsureTag(ctx, label, "user")
	must(t, err)
	must(t, cat.UpsertVideo(ctx, &catalog.Video{ID: "bg", DriveID: "other", FileID: "bg", Title: "bg"}))

	started, release := make(chan string, scanCount), make(chan struct{})
	type outcome struct {
		result Result
		err    error
	}
	finished := make(chan outcome, scanCount)
	var tasks sync.WaitGroup
	defer func() { cancel(); tasks.Wait() }()
	for i := range scanCount {
		src := &concurrentScanSource{id: fmt.Sprintf("drive-%d", i), started: started, release: release}
		for j := range filesPerScan {
			src.entries = append(src.entries, drives.Entry{ID: fmt.Sprintf("f-%d", j), Name: fmt.Sprintf("%s-%d-%d.mp4", label, i, j), Size: 123})
		}
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			res, err := New(cat, src, []string{".mp4"}, nil, nil).Scan(ctx, "root")
			finished <- outcome{res, err}
		}()
	}
	for range scanCount {
		<-started
	}
	metaErr := make(chan error, 1)
	tasks.Add(1)
	go func() {
		defer tasks.Done()
		<-release
		for i := 1; i <= scanCount*filesPerScan*2; i++ {
			if err := cat.UpdateVideoMeta(ctx, "bg", catalog.VideoMetaPatch{DurationSeconds: i}); err != nil {
				metaErr <- err
				return
			}
		}
		metaErr <- nil
	}()
	close(release)
	for range scanCount {
		got := <-finished
		if got.err != nil || len(got.result.Issues) != 0 || got.result.Stats.Added != filesPerScan {
			t.Fatalf("scan = %+v err=%v", got.result, got.err)
		}
	}
	must(t, <-metaErr)
	for i := range scanCount {
		vs, err := cat.ListVideosByDrive(ctx, fmt.Sprintf("drive-%d", i))
		must(t, err)
		if len(vs) != filesPerScan {
			t.Fatalf("drive-%d stored %d, want %d", i, len(vs), filesPerScan)
		}
		for _, v := range vs {
			if !slices.Equal(v.Tags, []string{label}) {
				t.Errorf("%s tags=%v", v.ID, v.Tags)
			}
		}
	}
}
