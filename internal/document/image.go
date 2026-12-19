package document

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
)

// Re-encode a bounded preview, stripping metadata and trailing bytes.
func preview(ctx context.Context, data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, errInvalid
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 16000 || cfg.Height > 16000 || cfg.Width*cfg.Height > 16_000_000 {
		return nil, errLimit
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errInvalid
	}
	const edge = 1800
	scale := max(cfg.Width, cfg.Height, edge)
	dst := image.NewRGBA(image.Rect(0, 0, max(1, cfg.Width*edge/scale), max(1, cfg.Height*edge/scale)))
	for y := range dst.Rect.Dy() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for x := range dst.Rect.Dx() {
			r, g, b, a := img.At(x*scale/edge, y*scale/edge).RGBA()
			white := 0xffff - a
			dst.SetRGBA(x, y, color.RGBA{R: uint8((r + white) >> 8), G: uint8((g + white) >> 8), B: uint8((b + white) >> 8), A: 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88}); err != nil {
		return nil, errInvalid
	}
	if out.Len() > 4<<20 {
		return nil, errLimit
	}
	return out.Bytes(), nil
}
