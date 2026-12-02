package imaging

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/svgvalidation"
)

const svgRenderTimeout = 10 * time.Second

// SVGSubprocessFunc executes an isolated subprocess to rasterize SVG bytes into WebP.
type SVGSubprocessFunc func(ctx context.Context, svgData []byte, width, height int) ([]byte, error)

// ComputeSVGThumbnailTarget computes bounded target (width, height) using Python-parity rounding.
func ComputeSVGThumbnailTarget(svgData []byte, maxSide int, maxFileBytes int, maxPixels int64) (int, int, error) {
	w, h, err := svgvalidation.ValidateSVGBytes(svgData, maxFileBytes, maxPixels)
	if err != nil {
		return 0, 0, err
	}
	maxDim := max(w, h)
	if maxDim <= 0 || maxSide <= 0 {
		return 0, 0, svgvalidation.ErrInvalidSVG
	}
	scale := min(1.0, float64(maxSide)/float64(maxDim))
	outW := max(1, int(math.RoundToEven(float64(w)*scale)))
	outH := max(1, int(math.RoundToEven(float64(h)*scale)))
	return outW, outH, nil
}

// RenderSVGThumbnailSandboxed validates SVG statically, then re-execs the current binary's `svg-render`
// subcommand with a 10s timeout (rlimit enforced in the child subcommand).
func RenderSVGThumbnailSandboxed(
	ctx context.Context,
	svgData []byte,
	maxSide int,
	maxFileBytes int,
	maxPixels int64,
	runner SVGSubprocessFunc,
) ([]byte, error) {
	outW, outH, err := ComputeSVGThumbnailTarget(svgData, maxSide, maxFileBytes, maxPixels)
	if err != nil {
		return nil, err
	}
	if runner != nil {
		return runner(ctx, svgData, outW, outH)
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable for svg-render: %w", err)
	}
	// When invoked from `go test` binaries (which don't implement main()'s `svg-render` subcommand),
	// fall back cleanly to in-process libvips/librsvg rendering unless GO_SVG_SUBPROCESS_REQUIRED=1.
	if strings.HasSuffix(exe, ".test") && os.Getenv("GO_SVG_SUBPROCESS_REQUIRED") != "1" {
		return RenderSVGRasterToWebP(svgData, outW, outH)
	}

	return RunSVGRenderSubprocess(ctx, exe, svgData, outW, outH)
}

// RunSVGRenderSubprocess runs `<binary> svg-render <w> <h>` piping svgData on stdin and reading WebP from stdout.
func RunSVGRenderSubprocess(ctx context.Context, binaryPath string, svgData []byte, width, height int) ([]byte, error) {
	subCtx, cancel := context.WithTimeout(ctx, svgRenderTimeout)
	defer cancel()

	cmd := exec.CommandContext(subCtx, binaryPath, "svg-render", strconv.Itoa(width), strconv.Itoa(height))
	cmd.Stdin = bytes.NewReader(svgData)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		tail := strings.TrimSpace(stderr.String())
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		if tail != "" {
			return nil, fmt.Errorf("svg-render subprocess failed: %v: %s", err, tail)
		}
		return nil, fmt.Errorf("svg-render subprocess failed: %w", err)
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("svg-render produced empty output")
	}
	return stdout.Bytes(), nil
}
