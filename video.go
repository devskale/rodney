// Video recording (fork skale): start-video / stop-video — frame capture via
// CDP screencast, disk cap (videoMaxMiB), GIF assembly in-process (no ffmpeg),
// MP4 via ffmpeg when present. Extracted 1:1 from main.go; nothing changed but
// the file. The 2026-10-07 disk-full incident (6d6ba90) lives in the caps here.
package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	_ "image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// --- Video recording ---

// fork(skale): recording disk cap ------------------------------------------------
// Frames accumulate on disk for as long as a recording stays active across CLI
// invocations (capture re-attaches on every command) — an unattended recording
// can fill the disk (ENOSPC incident 2026-10-07). start-video therefore caps
// total frame bytes (default 2 GiB, --max-mib to override, 0 = unlimited).
// When the cap hits, capture stops and a CAPPED marker is written into the
// frames dir so stop-video can report it.

const defaultVideoMaxMiB = 2048

const videoCapMarkerFile = "CAPPED"

// videoMaxBytes converts a MiB limit to bytes; <= 0 means unlimited.
func videoMaxBytes(mib int) int64 {
	if mib <= 0 {
		return 0
	}
	return int64(mib) << 20
}

// sumFrameBytes totals existing frame_*.jpeg sizes in dir.
func sumFrameBytes(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "frame_") && strings.HasSuffix(e.Name(), ".jpeg") {
			if info, err := e.Info(); err == nil {
				total += info.Size()
			}
		}
	}
	return total
}

// writeCapMarker records that the frame cap was hit (bytes total).
func writeCapMarker(dir string, total int64) {
	os.WriteFile(filepath.Join(dir, videoCapMarkerFile), []byte(fmt.Sprintf("%d\n", total)), 0644)
}

// readCapMarker returns the total frame bytes at cap time, or ok=false.
func readCapMarker(dir string) (total int64, ok bool) {
	data, err := os.ReadFile(filepath.Join(dir, videoCapMarkerFile))
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// startVideo enables video recording: sets state flag and creates frames dir.
func startVideo(maxMiB int) error {
	s, err := loadState()
	if err != nil {
		return err
	}
	if s.VideoRecording {
		return fmt.Errorf("video recording already in progress")
	}
	s.VideoDir = filepath.Join(stateDir(), "video-frames")
	if err := os.MkdirAll(s.VideoDir, 0755); err != nil {
		return fmt.Errorf("failed to create video dir: %w", err)
	}
	s.VideoRecording = true
	s.VideoMaxBytes = videoMaxBytes(maxMiB) // fork(skale): 0 = unlimited
	return saveState(s)
}

func cmdStartVideo(args []string) {
	fs := flag.NewFlagSet("start-video", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	maxMiB := fs.Int("max-mib", defaultVideoMaxMiB, "cap total frame bytes in MiB (0 = unlimited)")
	if err := fs.Parse(args); err != nil {
		fatal("%v", err)
	}
	if err := startVideo(*maxMiB); err != nil {
		fatal("%v", err)
	}
	if *maxMiB > 0 {
		fmt.Printf("Video recording started (cap: %d MiB)\n", *maxMiB)
	} else {
		fmt.Println("Video recording started (no cap)")
	}
}

// VideoResult holds the result of stop-video.
type VideoResult struct {
	FrameCount     int
	UniqueFrames   int    // for GIF: frames after deduplication
	OutputFile     string // empty if assembly failed
	FallbackFormat bool   // true if fell back to GIF because ffmpeg was unavailable
	Capped         bool   // fork(skale): recording hit the frame-byte cap
	CappedBytes    int64  // total frame bytes when the cap hit
	CapLimit       int64  // effective cap in bytes (0 = unlimited)
}

// stopVideo stops recording, optionally assembles video, clears state.
func stopVideo(outputFile string) (*VideoResult, error) {
	s, err := loadState()
	if err != nil {
		return nil, err
	}
	if !s.VideoRecording {
		return nil, fmt.Errorf("video recording is not active (run 'rodney start-video' first)")
	}

	framesDir := s.VideoDir
	frameCount := countFrames(framesDir)

	result := &VideoResult{FrameCount: frameCount}

	// fork(skale): report whether the recording hit the frame cap
	if cappedBytes, wasCapped := readCapMarker(framesDir); wasCapped {
		result.Capped = true
		result.CappedBytes = cappedBytes
	}
	result.CapLimit = s.VideoMaxBytes

	// Assemble output if we have frames
	if frameCount > 0 && outputFile != "" {
		if strings.HasSuffix(strings.ToLower(outputFile), ".gif") {
			gifResult, err := assembleGIF(framesDir, outputFile)
			if err != nil {
				return nil, fmt.Errorf("GIF assembly failed: %w", err)
			}
			result.OutputFile = gifResult.OutputFile
			result.UniqueFrames = gifResult.UniqueFrames
		} else {
			assembled, err := assembleVideo(framesDir, outputFile)
			if err == nil {
				result.OutputFile = assembled
			} else {
				// ffmpeg not available — fall back to GIF
				gifFile := strings.TrimSuffix(outputFile, filepath.Ext(outputFile)) + ".gif"
				if gifResult, gifErr := assembleGIF(framesDir, gifFile); gifErr == nil {
					result.OutputFile = gifResult.OutputFile
					result.UniqueFrames = gifResult.UniqueFrames
					result.FallbackFormat = true
				}
			}
		}
	}

	// Clean up: remove frames dir
	os.RemoveAll(framesDir)

	// Clear state
	s.VideoRecording = false
	s.VideoDir = ""
	saveState(s)

	return result, nil
}

func cmdStopVideo(args []string) {
	outputFile := ""
	if len(args) > 0 {
		outputFile = args[0]
	} else {
		outputFile = nextAvailableFile("recording", ".gif")
	}

	result, err := stopVideo(outputFile)
	if err != nil {
		fatal("%v", err)
	}

	if result.OutputFile != "" {
		if result.FallbackFormat {
			fmt.Fprintf(os.Stderr, "ffmpeg not found, saving as GIF instead\n")
		}
		if result.Capped { // fork(skale): cap was hit during capture
			fmt.Fprintf(os.Stderr, "recording hit the %d MiB frame cap (%d bytes) — output contains frames up to the cap\n",
				result.CapLimit>>20, result.CappedBytes)
		}
		if result.UniqueFrames > 0 && result.UniqueFrames < result.FrameCount {
			fmt.Printf("Saved %s (%d frames, %d unique)\n", result.OutputFile, result.FrameCount, result.UniqueFrames)
		} else {
			fmt.Printf("Saved %s (%d frames)\n", result.OutputFile, result.FrameCount)
		}
	} else if result.FrameCount > 0 {
		fmt.Printf("Captured %d frames but assembly failed\n", result.FrameCount)
	} else {
		fmt.Println("No frames captured")
	}
}

// assembleVideo uses ffmpeg to combine frames into an MP4 video.
// Returns the output file path on success.
func assembleVideo(framesDir, outputFile string) (string, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", fmt.Errorf("ffmpeg not found: %w", err)
	}

	// Read metadata for variable frame timing
	metaPath := filepath.Join(framesDir, "meta.jsonl")
	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		// Fallback: use constant framerate
		return assembleConstantFPS(ffmpeg, framesDir, outputFile)
	}

	return assembleVariableFPS(ffmpeg, framesDir, outputFile, metaData)
}

// assembleConstantFPS assembles frames at a fixed 10fps.
func assembleConstantFPS(ffmpeg, framesDir, outputFile string) (string, error) {
	cmd := exec.Command(ffmpeg, "-y",
		"-framerate", "10",
		"-i", filepath.Join(framesDir, "frame_%06d.jpeg"),
		"-c:v", "libx264",
		"-pix_fmt", "yuv420p",
		"-preset", "fast",
		outputFile,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg failed: %v: %s", err, output)
	}
	return outputFile, nil
}

// assembleVariableFPS uses ffmpeg concat demuxer with per-frame durations from metadata.
func assembleVariableFPS(ffmpeg, framesDir, outputFile string, metaData []byte) (string, error) {
	type frameMeta struct {
		Idx int     `json:"idx"`
		Ts  float64 `json:"ts"`
	}

	lines := strings.Split(strings.TrimSpace(string(metaData)), "\n")
	var frames []frameMeta
	for _, line := range lines {
		var fm frameMeta
		if err := json.Unmarshal([]byte(line), &fm); err == nil {
			frames = append(frames, fm)
		}
	}

	if len(frames) < 2 {
		return assembleConstantFPS(ffmpeg, framesDir, outputFile)
	}

	// Write concat demuxer file
	concatPath := filepath.Join(framesDir, "concat.txt")
	f, err := os.Create(concatPath)
	if err != nil {
		return assembleConstantFPS(ffmpeg, framesDir, outputFile)
	}
	for i, fm := range frames {
		framePath := filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpeg", fm.Idx))
		fmt.Fprintf(f, "file '%s'\n", framePath)
		if i < len(frames)-1 {
			dur := frames[i+1].Ts - fm.Ts
			if dur <= 0 {
				dur = 0.033
			}
			fmt.Fprintf(f, "duration %.6f\n", dur)
		} else {
			fmt.Fprintf(f, "duration 0.033\n")
		}
	}
	f.Close()

	cmd := exec.Command(ffmpeg, "-y",
		"-f", "concat", "-safe", "0",
		"-i", concatPath,
		"-c:v", "libx264",
		"-pix_fmt", "yuv420p",
		"-preset", "fast",
		outputFile,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("ffmpeg failed: %v: %s", err, output)
	}
	return outputFile, nil
}

// GIFResult holds stats from GIF assembly.
type GIFResult struct {
	OutputFile   string
	InputFrames  int
	UniqueFrames int
}

// assembleGIF creates an animated GIF from JPEG frames with frame deduplication.
// Identical consecutive frames are merged into a single frame with extended duration.
func assembleGIF(framesDir, outputFile string) (*GIFResult, error) {
	// Read metadata for frame timing
	metaPath := filepath.Join(framesDir, "meta.jsonl")
	metaData, _ := os.ReadFile(metaPath)

	type frameMeta struct {
		Idx int     `json:"idx"`
		Ts  float64 `json:"ts"`
	}
	var metas []frameMeta
	if len(metaData) > 0 {
		for _, line := range strings.Split(strings.TrimSpace(string(metaData)), "\n") {
			var fm frameMeta
			if json.Unmarshal([]byte(line), &fm) == nil {
				metas = append(metas, fm)
			}
		}
	}

	// List frame files in order
	entries, err := os.ReadDir(framesDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read frames dir: %w", err)
	}
	var frameFiles []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "frame_") && strings.HasSuffix(e.Name(), ".jpeg") {
			frameFiles = append(frameFiles, filepath.Join(framesDir, e.Name()))
		}
	}
	sort.Strings(frameFiles)

	if len(frameFiles) == 0 {
		return nil, fmt.Errorf("no frames to assemble")
	}

	// Build timing lookup: index -> duration in centiseconds (1/100 sec)
	frameDurations := make(map[int]int) // frame index -> delay in centiseconds
	for i := 0; i < len(metas)-1; i++ {
		dur := metas[i+1].Ts - metas[i].Ts
		if dur <= 0 {
			dur = 0.033
		}
		cs := int(dur*100 + 0.5) // convert to centiseconds, rounded
		if cs < 2 {
			cs = 2 // GIF minimum delay is 2cs (20ms) in most viewers
		}
		frameDurations[metas[i].Idx] = cs
	}

	// Process frames: decode JPEG, quantize to paletted, deduplicate
	pal := palette.Plan9
	var gifImages []*image.Paletted
	var gifDelays []int
	var prevPix []byte
	inputCount := len(frameFiles)

	for i, path := range frameFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			continue
		}

		// Quantize to 256-color paletted image
		bounds := img.Bounds()
		paletted := image.NewPaletted(bounds, pal)
		draw.FloydSteinberg.Draw(paletted, bounds, img, image.Point{})

		// Determine this frame's duration
		delay := 3 // default 30ms
		// Extract index from filename for metadata lookup
		base := filepath.Base(path)
		if idx, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(base, "frame_"), ".jpeg")); err == nil {
			if d, ok := frameDurations[idx]; ok {
				delay = d
			}
		}
		// Last frame gets default delay if not in metadata
		if i == len(frameFiles)-1 && delay == 3 {
			delay = 10 // 100ms for last frame
		}

		// Deduplicate: compare paletted pixels
		if prevPix != nil && bytes.Equal(paletted.Pix, prevPix) {
			// Same as previous frame — extend its delay
			gifDelays[len(gifDelays)-1] += delay
		} else {
			gifImages = append(gifImages, paletted)
			gifDelays = append(gifDelays, delay)
			prevPix = make([]byte, len(paletted.Pix))
			copy(prevPix, paletted.Pix)
		}
	}

	if len(gifImages) == 0 {
		return nil, fmt.Errorf("no valid frames decoded")
	}

	// Write GIF
	f, err := os.Create(outputFile)
	if err != nil {
		return nil, fmt.Errorf("failed to create output file: %w", err)
	}
	defer f.Close()

	err = gif.EncodeAll(f, &gif.GIF{
		Image:     gifImages,
		Delay:     gifDelays,
		LoopCount: 0, // loop forever
	})
	if err != nil {
		return nil, fmt.Errorf("GIF encoding failed: %w", err)
	}

	return &GIFResult{
		OutputFile:   outputFile,
		InputFrames:  inputCount,
		UniqueFrames: len(gifImages),
	}, nil
}

// startVideoCapture begins CDP screencast on the given page, writing JPEG frames
// and metadata to framesDir. It returns a stop function that stops the screencast
// and returns the number of frames captured in this session.
// fork(skale): maxBytes caps total frame bytes (seeded with existing frames so
// the cap holds across CLI invocations); 0 = unlimited. On cap hit the capture
// stops itself and a CAPPED marker is left in framesDir for stop-video.
func startVideoCapture(page *rod.Page, framesDir string, maxBytes int64) (stop func() int) {
	os.MkdirAll(framesDir, 0755)

	// Count existing frames to continue numbering
	startIdx := countFrames(framesDir)
	// Seed the byte counter with existing frames (cap spans invocations)
	seed := sumFrameBytes(framesDir)

	var mu sync.Mutex
	captured := 0
	var written int64
	var capped bool

	// Open metadata file for appending
	metaPath := filepath.Join(framesDir, "meta.jsonl")
	metaFile, err := os.OpenFile(metaPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		// Non-fatal: we can still capture frames without metadata
		metaFile = nil
	}

	done := make(chan struct{})

	var stopOnce sync.Once
	stopInternal := func() {
		stopOnce.Do(func() {
			proto.PageStopScreencast{}.Call(page)
			close(done)
			// Give in-flight frames a moment to flush
			time.Sleep(50 * time.Millisecond)
			if metaFile != nil {
				metaFile.Close()
			}
		})
	}

	go page.EachEvent(func(e *proto.PageScreencastFrame) bool {
		select {
		case <-done:
			return true
		default:
		}

		mu.Lock()
		if capped { // already over the cap — unsubscribe
			mu.Unlock()
			return true
		}
		idx := startIdx + captured
		captured++
		mu.Unlock()

		framePath := filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpeg", idx))
		os.WriteFile(framePath, e.Data, 0644)

		if metaFile != nil && e.Metadata != nil {
			line := fmt.Sprintf(`{"idx":%d,"ts":%.6f}`+"\n", idx, float64(e.Metadata.Timestamp))
			mu.Lock()
			metaFile.WriteString(line)
			mu.Unlock()
		}

		// fork(skale): enforce the frame-byte cap
		mu.Lock()
		written += int64(len(e.Data))
		over := maxBytes > 0 && seed+written > maxBytes
		if over {
			capped = true
		}
		total := seed + written
		mu.Unlock()
		if over {
			writeCapMarker(framesDir, total)
			go stopInternal() // stop screencast without blocking the event loop
		}

		proto.PageScreencastFrameAck{SessionID: e.SessionID}.Call(page)
		return false
	})()

	quality := 80
	everyNth := 1
	proto.PageStartScreencast{
		Format:        proto.PageStartScreencastFormatJpeg,
		Quality:       &quality,
		EveryNthFrame: &everyNth,
	}.Call(page)

	return func() int {
		stopInternal()
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
}

// countFrames counts existing frame_NNNNNN.jpeg files in a directory.
func countFrames(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "frame_") && strings.HasSuffix(e.Name(), ".jpeg") {
			n++
		}
	}
	return n
}

// pageMatches reports whether a page's URL or title contains q
// (case-insensitive substring). The pattern behind `pages <pattern>`
// filtering and `page <pattern>` attach-to-any — loose by design: the agent
// lists first (`pages dashboard`) when it must be specific.
