package logview

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultLines is the default number of recent records displayed by logs.
	DefaultLines = 50
	// MaxLines is the maximum --lines count permitted by the logs contract.
	MaxLines = 100_000
	// DefaultMaxRecordBytes is the 4 MiB per-record byte cap.
	DefaultMaxRecordBytes = 4 * 1024 * 1024
	defaultPollInterval   = 150 * time.Millisecond
	readChunkSize         = 32 * 1024
	ringInitCapMax        = 256
	tailSampleSize        = 64
)

var (
	errNotRegularFile = errors.New("log path is not a regular file")
	errSymlinkPath    = errors.New("refusing to follow symlinked log path")
)

// Source reads and optionally streams log records into w.
type Source interface {
	Show(ctx context.Context, w io.Writer, opts ViewOptions) error
}

// FileSpec describes one active log file (and optional component name / rotated-backup finder).
//
//exhaustruct:optional
type FileSpec struct {
	Path         string
	Component    string
	RotatedPaths func(activePath string) ([]string, error)
}

// FileSource reads and watches one or more local log files with rotation and truncation support.
type FileSource struct {
	Files []FileSpec
}

// ViewOptions configures filtering, tailing, watching, and rendering for a Source.
//
//exhaustruct:optional
type ViewOptions struct {
	Lines          int
	All            bool
	Watch          bool
	Filter         Filter
	Render         RenderOptions
	MaxRecordBytes int
	PollInterval   time.Duration
	Warn           io.Writer
	AllowPlainText bool
}

type sequencedRecord struct {
	rec       Record
	sourceIdx int
	seq       int64
}

//exhaustruct:optional
type fileTailer struct {
	spec          FileSpec
	sourceIdx     int
	file          *os.File
	info          os.FileInfo
	offset        int64
	partial       []byte
	skipToNewline bool
	lineNum       int64
	headSample    []byte
	tailSample    []byte
}

//exhaustruct:optional
type recordRing struct {
	limit int
	buf   []sequencedRecord
	head  int
	full  bool
}

type historyReadState struct {
	path      string
	component string
	sourceIdx int
	seq       *int64
	ring      *recordRing
	opts      ViewOptions
	maxBytes  int
}

type boundedLine struct {
	data       []byte
	rawLen     int64
	tooLong    bool
	hasNewline bool
}

// Show displays historical matching records (and watches for new records when opts.Watch is true).
func (s FileSource) Show(ctx context.Context, w io.Writer, opts ViewOptions) error {
	if !opts.Watch && !opts.All && opts.Lines == 0 {
		return nil
	}

	maxBytes, pollInterval := resolveViewDefaults(opts)

	activeFiles := s.selectedFiles(opts.Filter)
	if len(activeFiles) == 0 {
		return nil
	}

	if len(s.Files) > 1 {
		opts.Render.InjectComponent = true
	}

	if opts.Watch && !opts.All && opts.Lines == 0 {
		return watchFilesFromEOF(ctx, w, activeFiles, opts, maxBytes, pollInterval)
	}

	tailers, retained, err := loadActiveHistory(activeFiles, opts, maxBytes)
	if err != nil {
		return err
	}
	defer closeTailers(tailers)

	if err := emitRetainedRecords(w, retained, len(activeFiles) > 1, opts); err != nil {
		return err
	}

	if !opts.Watch {
		return nil
	}

	watchOpts := opts
	watchOpts.Render.SameDayElision = false

	return watchTailers(ctx, w, tailers, watchOpts, maxBytes, pollInterval)
}

// DiscoverRotatedBackups locates rotated backups for activePath ordered oldest-to-newest.
// Supports numbered backups (<active>.N, highest N first) and <stem>.prev<ext> / <active>.prev.
func DiscoverRotatedBackups(activePath string) ([]string, error) {
	dir := filepath.Dir(activePath)
	base := filepath.Base(activePath)

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}

		return nil, fmt.Errorf("read log directory %s: %w", dir, err)
	}

	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	prevName := stem + ".prev" + ext
	altPrevName := base + ".prev"

	type numbered struct {
		num  int
		path string
	}

	var (
		nums  []numbered
		prevs []string
	)

	for _, entry := range entries {
		name := entry.Name()
		if name == base {
			continue
		}

		if name == prevName || name == altPrevName {
			prevs = append(prevs, filepath.Join(dir, name))
			continue
		}

		if suffix, ok := strings.CutPrefix(name, base+"."); ok {
			if n, convErr := strconv.Atoi(suffix); convErr == nil && n > 0 {
				nums = append(nums, numbered{num: n, path: filepath.Join(dir, name)})
			}
		}
	}

	slices.SortFunc(nums, func(a numbered, b numbered) int {
		return b.num - a.num
	})
	slices.Sort(prevs)

	result := make([]string, 0, len(nums)+len(prevs))
	for _, item := range nums {
		result = append(result, item.path)
	}

	result = append(result, prevs...)

	return result, nil
}

func resolveViewDefaults(opts ViewOptions) (int, time.Duration) {
	maxBytes := opts.MaxRecordBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxRecordBytes
	}

	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}

	return maxBytes, pollInterval
}

func watchFilesFromEOF(
	ctx context.Context,
	w io.Writer,
	activeFiles []FileSpec,
	opts ViewOptions,
	maxBytes int,
	pollInterval time.Duration,
) error {
	tailers, err := openTailersAtEOF(activeFiles)
	if err != nil {
		return err
	}
	defer closeTailers(tailers)

	return watchTailers(ctx, w, tailers, opts, maxBytes, pollInterval)
}

func loadActiveHistory(
	activeFiles []FileSpec,
	opts ViewOptions,
	maxBytes int,
) ([]*fileTailer, []sequencedRecord, error) {
	tailers := make([]*fileTailer, len(activeFiles))

	var retained []sequencedRecord

	for idx, spec := range activeFiles {
		tailer := &fileTailer{spec: spec, sourceIdx: idx}
		tailers[idx] = tailer

		records, err := readSourceHistory(spec, idx, tailer, opts, maxBytes)
		if err != nil {
			closeTailers(tailers)
			return nil, nil, err
		}

		retained = append(retained, records...)
	}

	return tailers, retained, nil
}

func emitRetainedRecords(
	w io.Writer,
	retained []sequencedRecord,
	multiSource bool,
	opts ViewOptions,
) error {
	if multiSource && len(retained) > 1 {
		slices.SortStableFunc(retained, compareSequenced)
	}

	if !opts.All && opts.Lines > 0 && len(retained) > opts.Lines {
		retained = retained[len(retained)-opts.Lines:]
	}

	renderOpts := applySameDayElision(opts, retained)

	for _, item := range retained {
		if err := WriteRecord(w, item.rec, renderOpts); err != nil {
			return err
		}
	}

	return nil
}

func applySameDayElision(opts ViewOptions, retained []sequencedRecord) RenderOptions {
	renderOpts := opts.Render
	if opts.Watch || opts.All || opts.Lines <= 0 || renderOpts.Relative || renderOpts.JSON {
		return renderOpts
	}

	now := time.Now()
	if renderOpts.Now != nil {
		now = renderOpts.Now()
	}

	rawRecs := make([]Record, len(retained))
	for i, item := range retained {
		rawRecs[i] = item.rec
	}

	renderOpts.SameDayElision = AllFromToday(rawRecs, now, resolveLocation(renderOpts))

	return renderOpts
}

func (s FileSource) selectedFiles(filter Filter) []FileSpec {
	selected := make([]FileSpec, 0, len(s.Files))
	for _, spec := range s.Files {
		if spec.Component != "" && !filter.matchesComponent(spec.Component) {
			continue
		}

		selected = append(selected, spec)
	}

	return selected
}

func compareSequenced(a sequencedRecord, b sequencedRecord) int {
	if a.rec.HasTime && b.rec.HasTime {
		if cmp := a.rec.Time.Compare(b.rec.Time); cmp != 0 {
			return cmp
		}
	} else if a.rec.HasTime != b.rec.HasTime {
		if a.rec.HasTime {
			return -1
		}

		return 1
	}

	if a.sourceIdx != b.sourceIdx {
		if a.sourceIdx < b.sourceIdx {
			return -1
		}

		return 1
	}

	if a.seq < b.seq {
		return -1
	}

	if a.seq > b.seq {
		return 1
	}

	return 0
}

func readSourceHistory(
	spec FileSpec,
	sourceIdx int,
	tailer *fileTailer,
	opts ViewOptions,
	maxBytes int,
) ([]sequencedRecord, error) {
	finder := spec.RotatedPaths
	if finder == nil {
		finder = DiscoverRotatedBackups
	}

	backups, err := finder(spec.Path)
	if err != nil {
		return nil, err
	}

	ringLimit := 0
	if !opts.All && opts.Lines > 0 {
		ringLimit = opts.Lines
	}

	ring := newRecordRing(ringLimit)

	var seq int64

	for _, backup := range backups {
		st := historyReadState{
			path:      backup,
			component: spec.Component,
			sourceIdx: sourceIdx,
			seq:       &seq,
			ring:      ring,
			opts:      opts,
			maxBytes:  maxBytes,
		}
		if err := readOneHistoryFile(st, false, nil); err != nil {
			return nil, err
		}
	}

	activeState := historyReadState{
		path:      spec.Path,
		component: spec.Component,
		sourceIdx: sourceIdx,
		seq:       &seq,
		ring:      ring,
		opts:      opts,
		maxBytes:  maxBytes,
	}
	if err := readOneHistoryFile(activeState, opts.Watch, tailer); err != nil {
		return nil, err
	}

	return ring.items(), nil
}

func readOneHistoryFile(st historyReadState, keepOpen bool, tailer *fileTailer) error {
	f, info, err := openRegularReadOnly(st.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	if !keepOpen {
		defer func() { _ = f.Close() }()
	}

	consumed, lineNum, readErr := scanHistoryReader(f, st, keepOpen, tailer)
	if readErr != nil {
		if keepOpen {
			_ = f.Close()
		}

		return fmt.Errorf("read %s: %w", st.path, readErr)
	}

	if keepOpen && tailer != nil {
		attachTailer(tailer, f, info, consumed, lineNum)
	}

	return nil
}

func scanHistoryReader(
	f *os.File,
	st historyReadState,
	keepOpen bool,
	tailer *fileTailer,
) (int64, int64, error) {
	reader := bufio.NewReaderSize(f, readChunkSize)

	var (
		lineNum  int64
		consumed int64
	)

	for {
		res, readErr := readBoundedLine(reader, st.maxBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return consumed, lineNum, readErr
		}

		isEOF := errors.Is(readErr, io.EOF)
		if res.rawLen == 0 && isEOF {
			return consumed, lineNum, nil
		}

		if keepOpen && !res.hasNewline && isEOF {
			if tailer != nil {
				tailer.partial = append([]byte(nil), res.data...)
				tailer.skipToNewline = res.tooLong
			}

			return consumed + res.rawLen, lineNum, nil
		}

		lineNum++
		consumed += res.rawLen
		recordHistoryLine(st, lineNum, res.data, res.tooLong)

		if isEOF {
			return consumed, lineNum, nil
		}
	}
}

func recordHistoryLine(st historyReadState, lineNum int64, line []byte, tooLong bool) {
	if tooLong {
		warnSkipped(
			st.opts.Warn,
			st.path,
			lineNum,
			fmt.Sprintf("exceeds %d-byte record cap", st.maxBytes),
		)

		return
	}

	rec, ok := parseForView(line, st.component, st.path, lineNum, st.opts)
	if ok && st.opts.Filter.Matches(rec) {
		*st.seq++
		st.ring.push(sequencedRecord{rec: rec, sourceIdx: st.sourceIdx, seq: *st.seq})
	}
}

func attachTailer(
	tailer *fileTailer,
	f *os.File,
	info os.FileInfo,
	consumed int64,
	lineNum int64,
) {
	tailer.file = f
	tailer.info = info
	tailer.offset = consumed
	tailer.lineNum = lineNum

	if _, seekErr := f.Seek(consumed, io.SeekStart); seekErr != nil {
		_ = f.Close()
		tailer.file = nil

		return
	}

	if !tailer.captureSamples() {
		if _, resetSeekErr := f.Seek(0, io.SeekStart); resetSeekErr != nil {
			_ = f.Close()
			tailer.file = nil

			return
		}

		tailer.offset = 0
		tailer.partial = nil
		tailer.skipToNewline = false
		tailer.lineNum = 0
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (boundedLine, error) {
	var (
		buf       []byte
		bytesRead int64
		tooLong   bool
	)

	for {
		frag, err := r.ReadSlice('\n')
		bytesRead += int64(len(frag))

		if !tooLong {
			if len(buf)+len(frag) > maxBytes {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}

		if err == nil {
			return boundedLine{
				data:       buf,
				rawLen:     bytesRead,
				tooLong:    tooLong,
				hasNewline: true,
			}, nil
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}

		res := boundedLine{
			data:       buf,
			rawLen:     bytesRead,
			tooLong:    tooLong,
			hasNewline: false,
		}
		if errors.Is(err, io.EOF) {
			return res, io.EOF
		}

		return res, fmt.Errorf("read line slice: %w", err)
	}
}

func parseForView(
	line []byte,
	component string,
	path string,
	lineNum int64,
	opts ViewOptions,
) (Record, bool) {
	rec, structured := ParseLine(line, component)
	if structured || opts.AllowPlainText {
		return rec, true
	}

	warnSkipped(opts.Warn, path, lineNum, "malformed JSON record")

	return Record{}, false
}

func warnSkipped(w io.Writer, path string, lineNum int64, reason string) {
	if w == nil {
		return
	}

	_, _ = fmt.Fprintf(w, "warning: skipped %s:%d (%s)\n", path, lineNum, reason)
}

func openTailersAtEOF(files []FileSpec) ([]*fileTailer, error) {
	tailers := make([]*fileTailer, 0, len(files))

	for idx, spec := range files {
		tailer := &fileTailer{spec: spec, sourceIdx: idx}

		f, info, err := openRegularReadOnly(spec.Path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				closeTailers(tailers)
				return nil, err
			}

			tailers = append(tailers, tailer)

			continue
		}

		endOffset, seekErr := f.Seek(0, io.SeekEnd)
		if seekErr != nil {
			_ = f.Close()

			closeTailers(tailers)

			return nil, fmt.Errorf("seek %s: %w", spec.Path, seekErr)
		}

		tailer.file = f
		tailer.info = info
		tailer.offset = endOffset

		if !tailer.captureSamples() {
			if _, resetSeekErr := f.Seek(0, io.SeekStart); resetSeekErr != nil {
				_ = f.Close()

				closeTailers(tailers)

				return nil, fmt.Errorf("seek %s: %w", spec.Path, resetSeekErr)
			}

			tailer.offset = 0
		}

		tailers = append(tailers, tailer)
	}

	return tailers, nil
}

func closeTailers(tailers []*fileTailer) {
	for _, t := range tailers {
		if t != nil && t.file != nil {
			_ = t.file.Close()
			t.file = nil
		}
	}
}

func watchTailers(
	ctx context.Context,
	w io.Writer,
	tailers []*fileTailer,
	opts ViewOptions,
	maxBytes int,
	pollInterval time.Duration,
) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		for _, tailer := range tailers {
			if err := tailer.poll(w, opts, maxBytes); err != nil {
				return err
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (t *fileTailer) reset() {
	if t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}

	t.info = nil
	t.offset = 0
	t.partial = nil
	t.skipToNewline = false
	t.lineNum = 0
	t.headSample = nil
	t.tailSample = nil
}

func (t *fileTailer) ensureOpen() (bool, error) {
	if t.file != nil {
		return true, nil
	}

	f, info, err := openRegularReadOnly(t.spec.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, err
	}

	t.file = f
	t.info = info
	t.offset = 0
	t.partial = nil
	t.skipToNewline = false
	t.lineNum = 0
	t.headSample = nil
	t.tailSample = nil

	return true, nil
}

func (t *fileTailer) poll(w io.Writer, opts ViewOptions, maxBytes int) error {
	ready, err := t.ensureOpen()
	if err != nil || !ready {
		return err
	}

	pathInfo, statErr := os.Stat(t.spec.Path)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return t.handleMissing(w, opts, maxBytes)
		}

		return fmt.Errorf("stat %s: %w", t.spec.Path, statErr)
	}

	if t.info != nil && !os.SameFile(t.info, pathInfo) {
		return t.handleRotation(w, opts, maxBytes)
	}

	if pathInfo.Size() < t.offset || t.prefixChanged() {
		return t.handleTruncation(w, opts, maxBytes, pathInfo)
	}

	t.info = pathInfo

	return t.drainOpen(w, opts, maxBytes)
}

func (t *fileTailer) handleMissing(w io.Writer, opts ViewOptions, maxBytes int) error {
	if err := t.drainOpen(w, opts, maxBytes); err != nil {
		return err
	}

	if err := t.flushPartial(w, opts, maxBytes); err != nil {
		return err
	}

	t.reset()

	return nil
}

func (t *fileTailer) handleRotation(w io.Writer, opts ViewOptions, maxBytes int) error {
	if err := t.drainOpen(w, opts, maxBytes); err != nil {
		return err
	}

	if err := t.flushPartial(w, opts, maxBytes); err != nil {
		return err
	}

	t.reset()

	ready, err := t.ensureOpen()
	if err != nil || !ready {
		return err
	}

	return t.drainOpen(w, opts, maxBytes)
}

func (t *fileTailer) handleTruncation(
	w io.Writer,
	opts ViewOptions,
	maxBytes int,
	pathInfo os.FileInfo,
) error {
	if err := t.resetForTruncation(w, opts, maxBytes, pathInfo); err != nil {
		return err
	}

	return t.drainOpen(w, opts, maxBytes)
}

func (t *fileTailer) resetForTruncation(
	w io.Writer,
	opts ViewOptions,
	maxBytes int,
	pathInfo os.FileInfo,
) error {
	if err := t.flushPartial(w, opts, maxBytes); err != nil {
		return err
	}

	if _, seekErr := t.file.Seek(0, io.SeekStart); seekErr != nil {
		return fmt.Errorf("seek truncated %s: %w", t.spec.Path, seekErr)
	}

	if pathInfo != nil {
		t.info = pathInfo
	} else if fdInfo, statErr := t.file.Stat(); statErr == nil {
		t.info = fdInfo
	}

	t.offset = 0
	t.partial = nil
	t.skipToNewline = false
	t.lineNum = 0
	t.headSample = nil
	t.tailSample = nil

	return nil
}

func (t *fileTailer) flushPartial(w io.Writer, opts ViewOptions, maxBytes int) error {
	if t.skipToNewline {
		t.lineNum++
		warnSkipped(
			opts.Warn,
			t.spec.Path,
			t.lineNum,
			fmt.Sprintf("exceeds %d-byte record cap", maxBytes),
		)
		t.skipToNewline = false
		t.partial = nil

		return nil
	}

	if len(t.partial) == 0 {
		return nil
	}

	return t.emitSegment(w, nil, opts, maxBytes)
}

func (t *fileTailer) captureSamples() bool {
	t.headSample = nil
	t.tailSample = nil

	if t.file == nil || t.offset <= 0 {
		return true
	}

	headLen := int(min(t.offset, tailSampleSize))

	head := make([]byte, headLen)
	if n, err := t.file.ReadAt(head, 0); err != nil || n != headLen {
		return false
	}

	if t.offset <= tailSampleSize {
		t.headSample = head
		t.tailSample = slices.Clone(head)

		return true
	}

	tail := make([]byte, tailSampleSize)
	if n, err := t.file.ReadAt(tail, t.offset-tailSampleSize); err != nil || n != tailSampleSize {
		return false
	}

	t.headSample = head
	t.tailSample = tail

	return true
}

func (t *fileTailer) recordSample(data []byte) {
	if len(data) == 0 {
		return
	}

	if len(t.headSample) < tailSampleSize {
		need := min(tailSampleSize-len(t.headSample), len(data))
		t.headSample = append(t.headSample, data[:need]...)
	}

	if len(data) >= tailSampleSize {
		t.tailSample = append(t.tailSample[:0], data[len(data)-tailSampleSize:]...)
		return
	}

	t.tailSample = append(t.tailSample, data...)
	if len(t.tailSample) > tailSampleSize {
		t.tailSample = slices.Clone(t.tailSample[len(t.tailSample)-tailSampleSize:])
	}
}

func (t *fileTailer) prefixChanged() bool {
	if t.file == nil || t.offset <= 0 {
		return false
	}

	if len(t.headSample) > 0 && !t.matchesSampleAt(0, t.headSample) {
		return true
	}

	if len(t.tailSample) > 0 && t.offset > int64(len(t.headSample)) {
		if !t.matchesSampleAt(t.offset-int64(len(t.tailSample)), t.tailSample) {
			return true
		}
	}

	return false
}

func (t *fileTailer) matchesSampleAt(offset int64, expected []byte) bool {
	buf := make([]byte, len(expected))
	n, err := t.file.ReadAt(buf, offset)

	return err == nil && n == len(expected) && bytes.Equal(buf, expected)
}

func (t *fileTailer) drainOpen(w io.Writer, opts ViewOptions, maxBytes int) error {
	var chunk [readChunkSize]byte

	for {
		n, err := t.file.Read(chunk[:])
		if n > 0 {
			truncated, chunkErr := t.drainReadChunk(w, chunk[:n], err, opts, maxBytes)
			if chunkErr != nil {
				return chunkErr
			}

			if truncated {
				continue
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return fmt.Errorf("read %s: %w", t.spec.Path, err)
		}

		if n == 0 {
			return nil
		}
	}
}

func (t *fileTailer) drainReadChunk(
	w io.Writer,
	data []byte,
	readErr error,
	opts ViewOptions,
	maxBytes int,
) (bool, error) {
	if t.offset > 0 && t.prefixChanged() {
		if truncErr := t.resetForTruncation(w, opts, maxBytes, nil); truncErr != nil {
			return false, truncErr
		}

		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return false, fmt.Errorf("read %s: %w", t.spec.Path, readErr)
		}

		return true, nil
	}

	t.offset += int64(len(data))
	t.recordSample(data)

	if emitErr := t.consumeBytes(w, data, opts, maxBytes); emitErr != nil {
		return false, emitErr
	}

	return false, nil
}

func (t *fileTailer) consumeBytes(
	w io.Writer,
	data []byte,
	opts ViewOptions,
	maxBytes int,
) error {
	for len(data) > 0 {
		nlIdx := bytes.IndexByte(data, '\n')
		if t.skipToNewline {
			data = t.advanceSkippedLine(data, nlIdx, opts.Warn, maxBytes)
			continue
		}

		if nlIdx < 0 {
			t.bufferPartial(data, maxBytes)
			return nil
		}

		seg := data[:nlIdx+1]
		data = data[nlIdx+1:]

		if err := t.emitSegment(w, seg, opts, maxBytes); err != nil {
			return err
		}
	}

	return nil
}

func (t *fileTailer) advanceSkippedLine(
	data []byte,
	nlIdx int,
	warn io.Writer,
	maxBytes int,
) []byte {
	if nlIdx < 0 {
		return nil
	}

	t.lineNum++
	warnSkipped(warn, t.spec.Path, t.lineNum, fmt.Sprintf("exceeds %d-byte record cap", maxBytes))
	t.skipToNewline = false
	t.partial = nil

	return data[nlIdx+1:]
}

func (t *fileTailer) bufferPartial(data []byte, maxBytes int) {
	if len(t.partial)+len(data) > maxBytes {
		t.partial = nil
		t.skipToNewline = true

		return
	}

	t.partial = append(t.partial, data...)
}

func (t *fileTailer) emitSegment(
	w io.Writer,
	seg []byte,
	opts ViewOptions,
	maxBytes int,
) error {
	if len(t.partial)+len(seg) > maxBytes {
		t.lineNum++
		warnSkipped(
			opts.Warn,
			t.spec.Path,
			t.lineNum,
			fmt.Sprintf("exceeds %d-byte record cap", maxBytes),
		)
		t.partial = nil

		return nil
	}

	line := seg
	if len(t.partial) > 0 {
		t.partial = append(t.partial, seg...)
		line = t.partial
		t.partial = nil
	}

	t.lineNum++

	rec, ok := parseForView(line, t.spec.Component, t.spec.Path, t.lineNum, opts)
	if !ok || !opts.Filter.Matches(rec) {
		return nil
	}

	return WriteRecord(w, rec, opts.Render)
}

func newRecordRing(limit int) *recordRing {
	if limit <= 0 {
		return &recordRing{limit: 0}
	}

	return &recordRing{
		limit: limit,
		buf:   make([]sequencedRecord, 0, min(limit, ringInitCapMax)),
	}
}

func (r *recordRing) push(item sequencedRecord) {
	if r.limit <= 0 {
		r.buf = append(r.buf, item)
		return
	}

	if len(r.buf) < r.limit {
		r.buf = append(r.buf, item)
		return
	}

	r.buf[r.head] = item
	r.head = (r.head + 1) % r.limit
	r.full = true
}

func (r *recordRing) items() []sequencedRecord {
	if !r.full {
		return r.buf
	}

	out := make([]sequencedRecord, 0, len(r.buf))
	out = append(out, r.buf[r.head:]...)
	out = append(out, r.buf[:r.head]...)

	return out
}
