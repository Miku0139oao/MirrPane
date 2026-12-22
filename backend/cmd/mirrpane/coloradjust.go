package main

import (
	"image"
	"math"
	"runtime"
	"sync"
)

// colorCoeffs is the video display adjustment (brightness, contrast,
// saturation) folded into one affine transform of the premultiplied RGBA
// channels:
//
//	out_c = clamp(m[c][0]*r + m[c][1]*g + m[c][2]*b + o[c]*a, 0, a)
//
// Coefficients are 16.16 fixed point. This is the transform the video surface
// used to run as a GPU shader:
//
//	c := rgb / a
//	l := 0.2126*r + 0.7152*g + 0.0722*b
//	s := l + (c-l)*saturation
//	s = (s-0.5)*contrast + 0.5 + brightness
//
// expanded into a matrix so each pixel is a few integer multiplies. Doing it
// on the CPU keeps MyGo's shader compiler (its Go parser, interpreter and HLSL
// backend) out of the binary; it runs only while a slider is off its default.
type colorCoeffs struct {
	m [3][3]int32
	o [3]int32
}

func fixed16(v float32) int32 {
	return int32(math.Round(float64(v) * 65536))
}

func newColorCoeffs(brightness, contrast, saturation float64) colorCoeffs {
	b, c, s := float32(brightness), float32(contrast), float32(saturation)
	const (
		wr = float32(0.2126)
		wg = float32(0.7152)
		wb = float32(0.0722)
	)
	k := c * (1 - s)
	cs := c * s
	var cc colorCoeffs
	cc.m[0] = [3]int32{fixed16(cs + k*wr), fixed16(k * wg), fixed16(k * wb)}
	cc.m[1] = [3]int32{fixed16(k * wr), fixed16(cs + k*wg), fixed16(k * wb)}
	cc.m[2] = [3]int32{fixed16(k * wr), fixed16(k * wg), fixed16(cs + k*wb)}
	off := 0.5 - 0.5*c + b
	for i := range cc.o {
		cc.o[i] = fixed16(off)
	}
	return cc
}

// adjustColorImage writes the color-adjusted copy of src into dst (which must
// hold at least w*h*4 bytes and must not overlap src) and returns it as a
// tightly packed *image.RGBA. Rows are split across goroutines; the picture is
// opaque video, so most pixels take the a==255 path.
func adjustColorImage(dst []byte, src *image.RGBA, cc colorCoeffs) *image.RGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	out := dst[:w*h*4]
	srcStart := src.PixOffset(src.Rect.Min.X, src.Rect.Min.Y)
	srcStride := src.Stride
	m00, m01, m02 := cc.m[0][0], cc.m[0][1], cc.m[0][2]
	m10, m11, m12 := cc.m[1][0], cc.m[1][1], cc.m[1][2]
	m20, m21, m22 := cc.m[2][0], cc.m[2][1], cc.m[2][2]
	o0, o1, o2 := cc.o[0], cc.o[1], cc.o[2]

	rows := func(y0, step int) {
		for y := y0; y < h; y += step {
			s := src.Pix[srcStart+y*srcStride:]
			s = s[:w*4]
			d := out[y*w*4 : (y+1)*w*4]
			for x := 0; x < len(s); x += 4 {
				a := int32(s[x+3])
				if a == 0 {
					d[x], d[x+1], d[x+2], d[x+3] = s[x], s[x+1], s[x+2], s[x+3]
					continue
				}
				r, g, b := int32(s[x]), int32(s[x+1]), int32(s[x+2])
				nr := (m00*r + m01*g + m02*b + o0*a + 32768) >> 16
				ng := (m10*r + m11*g + m12*b + o1*a + 32768) >> 16
				nb := (m20*r + m21*g + m22*b + o2*a + 32768) >> 16
				if nr < 0 {
					nr = 0
				} else if nr > a {
					nr = a
				}
				if ng < 0 {
					ng = 0
				} else if ng > a {
					ng = a
				}
				if nb < 0 {
					nb = 0
				} else if nb > a {
					nb = a
				}
				d[x], d[x+1], d[x+2], d[x+3] = byte(nr), byte(ng), byte(nb), byte(a)
			}
		}
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > h {
		workers = h
	}
	if workers <= 1 {
		rows(0, 1)
	} else {
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(y0 int) {
				defer wg.Done()
				rows(y0, workers)
			}(i)
		}
		wg.Wait()
	}
	return &image.RGBA{Pix: out, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
}

// adjustVideoColor returns the display-adjusted copy of img, reusing the app's
// scratch buffer so a steady stream allocates nothing.
func (a *mirrpaneApp) adjustVideoColor(img *image.RGBA) *image.RGBA {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if w <= 0 || h <= 0 {
		return img
	}
	need := w * h * 4
	if cap(a.colorBuf) < need {
		a.colorBuf = make([]byte, need)
	}
	cc := newColorCoeffs(a.prefs.Brightness, a.prefs.Contrast, a.prefs.Saturation)
	return adjustColorImage(a.colorBuf[:need], img, cc)
}
