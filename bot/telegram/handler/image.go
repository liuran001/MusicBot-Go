package handler

import (
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/nfnt/resize"
)

// maxCoverPixels caps the covers we decode. A progressive 4:4:4 JPEG needs about
// 18 bytes per pixel to decode and scale, so 3000x3000 already peaks at 160 MB;
// a 6000x6000 one took 630 MB and got the whole bot OOM-killed.
const maxCoverPixels = 3000 * 3000

var errCoverTooLarge = errors.New("cover dimensions too large")

// coverDecodeMu keeps concurrent downloads from stacking decode peaks.
var coverDecodeMu sync.Mutex

var qqCoverPath = regexp.MustCompile(`/music/photo_new/(T\d{3})(M\d{3})`)

// smallerCoverURL returns a 1200px variant of an original-size cover on CDNs
// known to resize on request, or "" when there is none.
func smallerCoverURL(coverURL string) string {
	switch {
	case qqCoverPath.MatchString(coverURL):
		return qqCoverPath.ReplaceAllString(coverURL, "/music/photo_new/${1}R1200x1200${2}")
	case strings.Contains(coverURL, ".music.126.net/") && !strings.Contains(coverURL, "?"):
		return coverURL + "?param=1200y1200"
	}
	return ""
}

// coverTooLarge reports whether decoding the image would exceed maxCoverPixels.
// It reads only the header; unreadable files are left for the decoder to reject.
func coverTooLarge(filePath string) bool {
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	cfg, _, err := image.DecodeConfig(file)
	return err == nil && int64(cfg.Width)*int64(cfg.Height) > maxCoverPixels
}

// resizeImg scales the image to 320x320 with padding.
func resizeImg(filePath string) (string, error) {
	if coverTooLarge(filePath) {
		return "", errCoverTooLarge
	}
	coverDecodeMu.Lock()
	defer coverDecodeMu.Unlock()

	img, err := decodeJPEGOrPNG(filePath)
	if err != nil {
		return "", err
	}

	width := img.Bounds().Dx()
	height := img.Bounds().Dy()
	widthNew := 320
	heightNew := 320

	var m image.Image
	if width/height >= widthNew/heightNew {
		m = resize.Resize(uint(widthNew), uint(height)*uint(widthNew)/uint(width), img, resize.Lanczos3)
	} else {
		m = resize.Resize(uint(width*heightNew/height), uint(heightNew), img, resize.Lanczos3)
	}

	// RGBA, not NRGBA: image/jpeg and image/draw both have fast paths keyed on
	// the concrete type, and NRGBA falls back to the generic per-pixel At()
	// path that boxes a color.Color for every one of the 320x320 pixels.
	newImg := image.NewRGBA(image.Rect(0, 0, 320, 320))
	if m.Bounds().Dx() > m.Bounds().Dy() {
		draw.Draw(newImg, image.Rectangle{
			Min: image.Point{Y: (320 - m.Bounds().Dy()) / 2},
			Max: image.Point{X: 320, Y: 320},
		}, m, m.Bounds().Min, draw.Src)
	} else {
		draw.Draw(newImg, image.Rectangle{
			Min: image.Point{X: (320 - m.Bounds().Dx()) / 2},
			Max: image.Point{X: 320, Y: 320},
		}, m, m.Bounds().Min, draw.Src)
	}

	outputPath := filePath + ".resize.jpg"
	out, err := os.Create(outputPath)
	if err != nil {
		return "", fmt.Errorf("create image file error %s", err)
	}
	success := false
	defer func() {
		_ = out.Close()
		if !success {
			_ = os.Remove(outputPath)
		}
	}()

	if err := jpeg.Encode(out, newImg, &jpeg.Options{Quality: 85}); err != nil {
		return "", err
	}
	if stat, err := out.Stat(); err == nil && stat.Size() > 200*1024 {
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if err := out.Truncate(0); err != nil {
			return "", err
		}
		if err := jpeg.Encode(out, newImg, &jpeg.Options{Quality: 60}); err != nil {
			return "", err
		}
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	success = true
	return outputPath, nil
}

func decodeJPEGOrPNG(filePath string) (image.Image, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
	}()

	img, jpegErr := jpeg.Decode(file)
	if jpegErr == nil {
		return img, nil
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	img, pngErr := png.Decode(file)
	if pngErr == nil {
		return img, nil
	}

	return nil, fmt.Errorf("image decode error %s", filePath)
}
