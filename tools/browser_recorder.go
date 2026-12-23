package tools

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

type CDPRecorder struct {
	mu          sync.Mutex
	isRecording bool
	browserCtx  context.Context
	ctx         context.Context
	cancel      context.CancelFunc
	outputPath  string
	sessionID   string
	frameCount  int
	startedAt   time.Time
	webmFile    *os.File
}

func NewCDPRecorder(outputDir string) *CDPRecorder {
	return &CDPRecorder{
		outputPath: outputDir,
	}
}

func (r *CDPRecorder) StartRecording(ctx context.Context, sessionID string, browserCtx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.isRecording {
		return fmt.Errorf("already recording")
	}

	if err := os.MkdirAll(r.outputPath, 0755); err != nil {
		return fmt.Errorf("failed to create recording dir: %w", err)
	}

	safeID := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, sessionID)
	filename := fmt.Sprintf("recording_%s_%d.webm", safeID, time.Now().Unix())
	outPath := filepath.Join(r.outputPath, filename)

	f, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("failed to create recording file: %w", err)
	}

	recCtx, recCancel := context.WithCancel(browserCtx)

	r.webmFile = f
	r.sessionID = sessionID
	r.isRecording = true
	r.frameCount = 0
	r.startedAt = time.Now()
	r.browserCtx = browserCtx
	r.ctx = recCtx
	r.cancel = recCancel

	go r.captureFrames(recCtx)

	return nil
}

func (r *CDPRecorder) captureFrames(ctx context.Context) {
	chromedp.ListenTarget(ctx, func(ev any) {
		if ctx.Err() != nil {
			return
		}
		e, ok := ev.(*page.EventScreencastFrame)
		if !ok {
			return
		}

		r.mu.Lock()
		if !r.isRecording || r.webmFile == nil {
			r.mu.Unlock()
			return
		}

		data, err := base64.StdEncoding.DecodeString(e.Data)
		if err != nil {
			r.mu.Unlock()
			return
		}

		if _, err := r.webmFile.Write(data); err != nil {
			r.mu.Unlock()
			return
		}

		r.frameCount++
		r.mu.Unlock()

		if err := page.ScreencastFrameAck(e.SessionID).Do(ctx); err != nil {
			return
		}
	})

	if err := page.StartScreencast().
		WithFormat(page.ScreencastFormatJpeg).
		WithQuality(60).
		WithEveryNthFrame(1).
		Do(ctx); err != nil {
		return
	}

	<-ctx.Done()
}

func (r *CDPRecorder) StopRecording() (string, error) {
	r.mu.Lock()
	if !r.isRecording {
		r.mu.Unlock()
		return "", fmt.Errorf("not recording")
	}

	r.isRecording = false
	browserCtx := r.browserCtx
	cancel := r.cancel
	f := r.webmFile
	r.browserCtx = nil
	r.ctx = nil
	r.cancel = nil
	r.webmFile = nil
	r.mu.Unlock()

	if browserCtx != nil && browserCtx.Err() == nil {
		stopCtx, stopCancel := context.WithTimeout(browserCtx, 2*time.Second)
		_ = page.StopScreencast().Do(stopCtx)
		stopCancel()
	}

	if cancel != nil {
		cancel()
	}

	outputPath := ""
	if f != nil {
		outputPath = f.Name()
		_ = f.Close()
	}

	return outputPath, nil
}

func (r *CDPRecorder) IsRecording() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isRecording
}

func (r *CDPRecorder) FrameCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frameCount
}

func (r *CDPRecorder) Duration() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.isRecording {
		return time.Since(r.startedAt)
	}
	return time.Since(r.startedAt)
}
