package ui

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"slices"
	"sync"

	"github.com/egoist/mygo/ui"
	_ "golang.org/x/image/webp"
)

const pluginImageCacheBudgetBytes int64 = 32 << 20 // 32 MiB decoded RGBA budget

// decodePluginRGBA validates image format & dimensions via image.DecodeConfig
// BEFORE full decoding, then converts into an immutable premultiplied *image.RGBA.
func decodePluginRGBA(raw []byte, allowedFormats []string, maxDim int, maxPixels int64) (*image.RGBA, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty image payload")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid image header: %w", err)
	}
	if !slices.Contains(allowedFormats, format) {
		return nil, fmt.Errorf("unsupported image format %q", format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxDim || cfg.Height > maxDim {
		return nil, fmt.Errorf("image dimensions %dx%d exceed %d", cfg.Width, cfg.Height, maxDim)
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return nil, fmt.Errorf("image pixel count %dx%d exceeds limit %d", cfg.Width, cfg.Height, maxPixels)
	}
	img, decodedFmt, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("image decode failed: %w", err)
	}
	if decodedFmt != format {
		return nil, fmt.Errorf("mismatched image format %q vs %q", decodedFmt, format)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > maxDim || h > maxDim || int64(w)*int64(h) > maxPixels {
		return nil, fmt.Errorf("decoded bounds %dx%d exceed limit", w, h)
	}
	// Always allocate a fresh tightly-packed premultiplied *image.RGBA snapshot
	// so MyGo Bitmap.Update owns immutable pixel memory.
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
	return dst, nil
}

type pluginImageCacheEntry struct {
	key    string
	bitmap *ui.Bitmap
	bytes  int64
	errMsg string
}

// pluginImageCache keeps bounded decoded MyGo bitmaps for plugin widget images
// and decodes cache misses asynchronously on a bounded worker semaphore so the
// UI thread never stalls or thrashes under multi-image layouts.
type pluginImageCache struct {
	mu       sync.Mutex
	budget   int64
	used     int64
	order    *list.List
	entries  map[string]*list.Element
	inFlight map[string][]func()
	sem      chan struct{}
}

func newPluginImageCache(budget int64) *pluginImageCache {
	if budget <= 0 {
		budget = pluginImageCacheBudgetBytes
	}
	return &pluginImageCache{
		budget:   budget,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		inFlight: make(map[string][]func()),
		sem:      make(chan struct{}, 2),
	}
}

var sharedPluginImages = newPluginImageCache(pluginImageCacheBudgetBytes)

func (c *pluginImageCache) getOrDecodeAsync(b64 string, maxBytes, maxDim int, maxPixels int64, onReady func()) (*ui.Bitmap, bool, string) {
	sum := sha256.Sum256([]byte(b64))
	key := hex.EncodeToString(sum[:])

	c.mu.Lock()
	if el, ok := c.entries[key]; ok {
		c.order.MoveToFront(el)
		ent := el.Value.(*pluginImageCacheEntry)
		c.mu.Unlock()
		return ent.bitmap, false, ent.errMsg
	}
	if waiters, pending := c.inFlight[key]; pending {
		if onReady != nil && len(waiters) < 8 {
			c.inFlight[key] = append(waiters, onReady)
		}
		c.mu.Unlock()
		return nil, true, ""
	}
	var waiters []func()
	if onReady != nil {
		waiters = append(waiters, onReady)
	}
	c.inFlight[key] = waiters
	c.mu.Unlock()

	go func() {
		c.sem <- struct{}{}
		defer func() { <-c.sem }()

		var bm *ui.Bitmap
		var size int64 = 256
		var errMsg string
		maxB64 := ((maxBytes + 2) / 3) * 4
		if len(b64) > maxB64 {
			errMsg = "Image exceeds size limit"
		} else if raw, err := base64.StdEncoding.DecodeString(b64); err != nil || len(raw) > maxBytes {
			errMsg = "Invalid or oversized base64 image"
		} else if rgba, err := decodePluginRGBA(raw, []string{"png", "jpeg", "webp"}, maxDim, maxPixels); err != nil {
			errMsg = err.Error()
		} else {
			bm = ui.NewBitmap(rgba)
			size = int64(len(rgba.Pix))
		}

		c.mu.Lock()
		ent := &pluginImageCacheEntry{key: key, bitmap: bm, bytes: size, errMsg: errMsg}
		if prev, ok := c.entries[key]; ok {
			c.order.MoveToFront(prev)
		} else {
			el := c.order.PushFront(ent)
			c.entries[key] = el
			c.used += size
			for c.used > c.budget && c.order.Len() > 1 {
				tail := c.order.Back()
				if tail == nil {
					break
				}
				old := tail.Value.(*pluginImageCacheEntry)
				c.order.Remove(tail)
				delete(c.entries, old.key)
				c.used -= old.bytes
			}
		}
		notify := c.inFlight[key]
		delete(c.inFlight, key)
		c.mu.Unlock()

		for _, fn := range notify {
			if fn != nil {
				fn()
			}
		}
	}()
	return nil, true, ""
}
