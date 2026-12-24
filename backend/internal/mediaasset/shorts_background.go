package mediaasset

import (
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
)

const (
	shortsBackgroundMaxDimension = 96
	shortsBackgroundBlurRadius   = 3
)

// ShortsBackgroundPath stores the tiny, pre-blurred texture used behind a
// contained shorts video. It is derived lazily from the normal 480px thumbnail.
func ShortsBackgroundPath(localDir, videoID string) string {
	return filepath.Join(
		localDir,
		"thumbs-shorts-bg",
		safeFilename(videoID, ".jpg"),
	)
}

// EnsureShortsBackground creates or refreshes a small pre-blurred JPEG. The
// runtime page can upscale this texture without asking the GPU to blur a
// viewport-sized layer on every slide.
func EnsureShortsBackground(sourcePath, destinationPath string) error {
	sourceInfo, err := os.Stat(sourcePath)
	if err != nil {
		return err
	}
	if destinationInfo, statErr := os.Stat(destinationPath); statErr == nil &&
		shortsBackgroundIsFresh(destinationInfo, sourceInfo) {
		return nil
	}

	frame, err := DecodeImage(sourcePath)
	if err != nil {
		return fmt.Errorf("decode shorts background source: %w", err)
	}

	resized := resizeForShortsBackground(frame)
	blurred := boxBlur(resized, shortsBackgroundBlurRadius)
	if err := os.MkdirAll(filepath.Dir(destinationPath), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destinationPath), ".shorts-bg-*.jpg")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)

	if err := jpeg.Encode(temp, blurred, &jpeg.Options{Quality: 58}); err != nil {
		_ = temp.Close()
		return fmt.Errorf("encode shorts background: %w", err)
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// Preserve the source generation timestamp so freshness checks also work
	// when files were restored with a timestamp slightly ahead of local time.
	if err := os.Chtimes(tempPath, sourceInfo.ModTime(), sourceInfo.ModTime()); err != nil {
		return err
	}
	if err := os.Rename(tempPath, destinationPath); err != nil {
		// Another request may have won the same lazy-generation race.
		if info, statErr := os.Stat(destinationPath); statErr == nil &&
			shortsBackgroundIsFresh(info, sourceInfo) {
			return nil
		}
		// Windows does not replace an existing destination atomically. Remove
		// only the stale derived file, then retry; a competing request either
		// wins the rename or leaves an equally fresh result for us to accept.
		if removeErr := os.Remove(destinationPath); removeErr != nil &&
			!os.IsNotExist(removeErr) {
			return err
		}
		if renameErr := os.Rename(tempPath, destinationPath); renameErr != nil {
			if info, statErr := os.Stat(destinationPath); statErr == nil &&
				shortsBackgroundIsFresh(info, sourceInfo) {
				return nil
			}
			return renameErr
		}
	}
	return nil
}

func shortsBackgroundIsFresh(destination, source os.FileInfo) bool {
	return destination.Size() > 0 &&
		!destination.ModTime().Before(source.ModTime())
}

func resizeForShortsBackground(source image.Image) *image.RGBA {
	bounds := source.Bounds()
	sourceWidth := bounds.Dx()
	sourceHeight := bounds.Dy()
	if sourceWidth <= 0 || sourceHeight <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 1, 1))
	}

	targetWidth := sourceWidth
	targetHeight := sourceHeight
	longest := max(sourceWidth, sourceHeight)
	if longest > shortsBackgroundMaxDimension {
		targetWidth = max(1, sourceWidth*shortsBackgroundMaxDimension/longest)
		targetHeight = max(1, sourceHeight*shortsBackgroundMaxDimension/longest)
	}

	target := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	for y := 0; y < targetHeight; y++ {
		sourceY := bounds.Min.Y + min(sourceHeight-1, y*sourceHeight/targetHeight)
		for x := 0; x < targetWidth; x++ {
			sourceX := bounds.Min.X + min(sourceWidth-1, x*sourceWidth/targetWidth)
			target.Set(x, y, source.At(sourceX, sourceY))
		}
	}
	return target
}

func boxBlur(source *image.RGBA, radius int) *image.RGBA {
	if radius <= 0 {
		return source
	}
	bounds := source.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	target := image.NewRGBA(bounds)
	if w <= 0 || h <= 0 {
		return target
	}

	// Two-pass separable sliding-window box blur computing exact un-divided
	// horizontal sums first and dividing once in the row-major vertical pass.
	// Output is bit-for-bit identical to the 2D box average in O(W*H) time.
	horiz := make([]uint32, w*h*4)
	initXEnd := min(w-1, radius)
	for y := range h {
		srcRow := source.Pix[y*source.Stride:]
		hRow := horiz[y*w*4:]
		var sr, sg, sb, sa uint32
		for sx := 0; sx <= initXEnd; sx++ {
			off := sx * 4
			sr += uint32(srcRow[off])
			sg += uint32(srcRow[off+1])
			sb += uint32(srcRow[off+2])
			sa += uint32(srcRow[off+3])
		}
		hRow[0], hRow[1], hRow[2], hRow[3] = sr, sg, sb, sa
		for x := 1; x < w; x++ {
			if addX := x + radius; addX < w {
				off := addX * 4
				sr += uint32(srcRow[off])
				sg += uint32(srcRow[off+1])
				sb += uint32(srcRow[off+2])
				sa += uint32(srcRow[off+3])
			}
			if remX := x - radius - 1; remX >= 0 {
				off := remX * 4
				sr -= uint32(srcRow[off])
				sg -= uint32(srcRow[off+1])
				sb -= uint32(srcRow[off+2])
				sa -= uint32(srcRow[off+3])
			}
			dstOff := x * 4
			hRow[dstOff] = sr
			hRow[dstOff+1] = sg
			hRow[dstOff+2] = sb
			hRow[dstOff+3] = sa
		}
	}

	countX := make([]uint32, w)
	for x := range w {
		countX[x] = uint32(min(w-1, x+radius) - max(0, x-radius) + 1)
	}
	rowLen := w * 4
	colSum := make([]uint32, rowLen)
	initYEnd := min(h-1, radius)
	for sy := 0; sy <= initYEnd; sy++ {
		hRow := horiz[sy*rowLen : (sy+1)*rowLen]
		for i, v := range hRow {
			colSum[i] += v
		}
	}
	for y := range h {
		if y > 0 {
			if addY := y + radius; addY < h {
				hRow := horiz[addY*rowLen : (addY+1)*rowLen]
				for i, v := range hRow {
					colSum[i] += v
				}
			}
			if remY := y - radius - 1; remY >= 0 {
				hRow := horiz[remY*rowLen : (remY+1)*rowLen]
				for i, v := range hRow {
					colSum[i] -= v
				}
			}
		}
		countY := uint32(min(h-1, y+radius) - max(0, y-radius) + 1)
		dstRow := target.Pix[y*target.Stride:]
		for x := range w {
			samples := countX[x] * countY
			off := x * 4
			dstRow[off] = uint8(colSum[off] / samples)
			dstRow[off+1] = uint8(colSum[off+1] / samples)
			dstRow[off+2] = uint8(colSum[off+2] / samples)
			dstRow[off+3] = uint8(colSum[off+3] / samples)
		}
	}
	return target
}
