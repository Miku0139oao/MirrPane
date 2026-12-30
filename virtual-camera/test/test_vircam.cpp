/*
 * Self-test for the MirrPane DirectShow virtual camera.
 *
 * Part 1 exercises the pure pixel conversion and scaling in vircam_format.cpp.
 * Part 2 drives the COM filter end to end: enumeration and IAMStreamConfig
 * caps, connecting to a fake input pin, the Pause preroll sample, Run frame
 * pacing and timestamps, picking up a new shared-memory picture, the attach
 * and heartbeat words in the shared header, Stop and resume, and Disconnect.
 * It uses sections of its own (MIRRPANE_VIRCAM_SECTION / MIRRPANE_VCAM_SECTION),
 * so a running MirrPane on this machine is never touched.
 */
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <dshow.h>
#include <dvdmedia.h>

#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <string>
#include <vector>

#include "mirrpane_shm.h"
#include "vircam_format.h"

/* Keep in sync with src/mirrpane_vircam.cpp. */
static const CLSID kVircamCLSID = {0x7c4e2b1a, 0x5d3f, 0x4a96, {0x9e, 0x2c, 0x1b, 0x8f, 0x6d, 0x3a, 0x4e, 0x57}};

static int g_failures = 0;

#define CHECK(cond)                                                              \
	do {                                                                         \
		if (!(cond)) {                                                           \
			printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond);               \
			g_failures++;                                                        \
		}                                                                        \
	} while (0)

#define CHECK_EQ_INT(got, want)                                                  \
	do {                                                                         \
		long long g_ = (long long)(got), w_ = (long long)(want);                 \
		if (g_ != w_) {                                                          \
			printf("FAIL %s:%d: %s = %lld, want %lld\n", __FILE__, __LINE__, #got, g_, w_); \
			g_failures++;                                                        \
		}                                                                        \
	} while (0)

#define CHECK_HR(hr)                                                             \
	do {                                                                         \
		HRESULT h_ = (hr);                                                       \
		if (FAILED(h_)) {                                                        \
			printf("FAIL %s:%d: %s = 0x%08lX\n", __FILE__, __LINE__, #hr, (unsigned long)h_); \
			g_failures++;                                                        \
		}                                                                        \
	} while (0)

/* ---------------------------------------------------------------------- */
/* Part 1: format conversion                                               */

static void TestFormatMath()
{
	CHECK_EQ_INT(vircam_frame_bytes(1920, 1080, VIRCAM_NV12), 1920 * 1080 * 3 / 2);
	CHECK_EQ_INT(vircam_frame_bytes(1920, 1080, VIRCAM_YUY2), 1920 * 1080 * 2);
	CHECK_EQ_INT(vircam_frame_bytes(640, 480, VIRCAM_RGB24), 640 * 480 * 3);
	CHECK_EQ_INT(vircam_frame_bytes(0, 480, VIRCAM_RGB24), 0);

	int w = 0, h = 0;
	CHECK(vircam_supported_size(0, &w, &h));
	CHECK_EQ_INT(w, 1920);
	CHECK_EQ_INT(h, 1080);
	CHECK(vircam_supported_size(2, &w, &h));
	CHECK_EQ_INT(w, 640);
	CHECK_EQ_INT(h, 480);
	CHECK(!vircam_supported_size(3, &w, &h));
	CHECK(!vircam_supported_size(-1, &w, &h));

	struct {
		int sw, sh, dw, dh;
		int x, y, w, h;
	} fits[] = {
		{1920, 1080, 1920, 1080, 0, 0, 1920, 1080},
		{1920, 1080, 1280, 720, 0, 0, 1280, 720},
		{1080, 2400, 1920, 1080, 716, 0, 486, 1080}, /* portrait phone letterboxed */
		{640, 480, 1280, 720, 160, 0, 960, 720},     /* 4:3 into 16:9 */
		{1920, 1080, 640, 480, 0, 60, 640, 360},     /* 16:9 into 4:3 */
		{4, 4, 64, 36, 14, 0, 36, 36},
		{4, 2, 8, 8, 0, 2, 8, 4},
	};
	for (size_t i = 0; i < sizeof(fits) / sizeof(fits[0]); i++) {
		struct vircam_rect r = vircam_fit_rect(fits[i].sw, fits[i].sh, fits[i].dw, fits[i].dh);
		if (r.x != fits[i].x || r.y != fits[i].y || r.w != fits[i].w || r.h != fits[i].h) {
			printf("FAIL fit_rect(%d,%d -> %d,%d) = %d,%d %dx%d, want %d,%d %dx%d\n",
			       fits[i].sw, fits[i].sh, fits[i].dw, fits[i].dh, r.x, r.y, r.w, r.h,
			       fits[i].x, fits[i].y, fits[i].w, fits[i].h);
			g_failures++;
		}
		CHECK((r.x & 1) == 0 && (r.y & 1) == 0 && (r.w & 1) == 0 && (r.h & 1) == 0);
	}

	uint8_t nv12[8 * 8 * 3 / 2];
	memset(nv12, 0xAA, sizeof(nv12));
	vircam_fill_black(nv12, 8, 8, VIRCAM_NV12);
	bool blackOk = true;
	for (int i = 0; i < 64; i++)
		blackOk = blackOk && nv12[i] == 16;
	for (int i = 64; i < 96; i++)
		blackOk = blackOk && nv12[i] == 128;
	CHECK(blackOk);

	uint8_t yuy2[4 * 2 * 2];
	memset(yuy2, 0xAA, sizeof(yuy2));
	vircam_fill_black(yuy2, 4, 2, VIRCAM_YUY2);
	for (int i = 0; i < 4 * 2; i++) {
		CHECK_EQ_INT(yuy2[i * 2], 16);
		CHECK_EQ_INT(yuy2[i * 2 + 1], 128);
	}

	uint8_t rgb[4 * 4 * 3];
	memset(rgb, 0xAA, sizeof(rgb));
	vircam_fill_black(rgb, 4, 4, VIRCAM_RGB24);
	bool rgbZero = true;
	for (size_t i = 0; i < sizeof(rgb); i++)
		rgbZero = rgbZero && rgb[i] == 0;
	CHECK(rgbZero);

	/* Solid red 4x4 RGBA -> 4x4 NV12: BT.709 studio range Y=63, U=102, V=240. */
	uint8_t red[4 * 4 * 4];
	for (int i = 0; i < 16; i++) {
		red[i * 4 + 0] = 255;
		red[i * 4 + 1] = 0;
		red[i * 4 + 2] = 0;
		red[i * 4 + 3] = 255;
	}
	uint8_t out[64];
	memset(out, 0xAA, sizeof(out));
	vircam_render(red, 4, 4, 16, 0, out, 4, 4, VIRCAM_NV12);
	for (int i = 0; i < 16; i++)
		CHECK_EQ_INT(out[i], 63);
	for (int i = 0; i < 4; i++) {
		CHECK_EQ_INT(out[16 + i * 2], 102); /* U */
		CHECK_EQ_INT(out[16 + i * 2 + 1], 240); /* V */
	}

	/* BGRA input: bytes 0,0,255 are red. */
	uint8_t bgra[4 * 4 * 4];
	for (int i = 0; i < 16; i++) {
		bgra[i * 4 + 0] = 0;
		bgra[i * 4 + 1] = 0;
		bgra[i * 4 + 2] = 255;
		bgra[i * 4 + 3] = 255;
	}
	memset(out, 0xAA, sizeof(out));
	vircam_render(bgra, 4, 4, 16, 1, out, 4, 4, VIRCAM_NV12);
	for (int i = 0; i < 16; i++)
		CHECK_EQ_INT(out[i], 63);

	/* Solid blue -> Y=32, U=240, V=118. */
	for (int i = 0; i < 16; i++) {
		red[i * 4 + 0] = 0;
		red[i * 4 + 2] = 255;
	}
	memset(out, 0xAA, sizeof(out));
	vircam_render(red, 4, 4, 16, 0, out, 4, 4, VIRCAM_NV12);
	for (int i = 0; i < 16; i++)
		CHECK_EQ_INT(out[i], 32);
	CHECK_EQ_INT(out[16], 240); /* U */
	CHECK_EQ_INT(out[17], 118); /* V */

	/* Solid green -> YUY2 Y=172, U=42, V=26. */
	for (int i = 0; i < 16; i++) {
		red[i * 4 + 0] = 0;
		red[i * 4 + 1] = 255;
		red[i * 4 + 2] = 0;
	}
	memset(out, 0xAA, sizeof(out));
	vircam_render(red, 4, 4, 16, 0, out, 4, 4, VIRCAM_YUY2);
	for (int i = 0; i < 8; i++) {
		CHECK_EQ_INT(out[i * 4 + 0], 172);
		CHECK_EQ_INT(out[i * 4 + 1], 42);
		CHECK_EQ_INT(out[i * 4 + 2], 172);
		CHECK_EQ_INT(out[i * 4 + 3], 26);
	}

	/* BT.709 studio-range checks: white, mid grey, yellow and cyan. The U
	   weights sum to zero, so neutral white and grey land exactly on U=128,
	   and yellow sits at the bottom of the studio chroma range (U=16). */
	{
		struct {
			uint8_t r, g, b;
			int y, u, v;
		} colors[] = {
			{255, 255, 255, 235, 128, 128},
			{128, 128, 128, 126, 128, 128},
			{255, 255, 0, 219, 16, 138},
			{0, 255, 255, 188, 154, 16},
		};
		for (size_t ci = 0; ci < sizeof(colors) / sizeof(colors[0]); ci++) {
			for (int i = 0; i < 16; i++) {
				red[i * 4 + 0] = colors[ci].r;
				red[i * 4 + 1] = colors[ci].g;
				red[i * 4 + 2] = colors[ci].b;
				red[i * 4 + 3] = 255;
			}
			memset(out, 0xAA, sizeof(out));
			vircam_render(red, 4, 4, 16, 0, out, 4, 4, VIRCAM_NV12);
			for (int i = 0; i < 16; i++)
				CHECK_EQ_INT(out[i], colors[ci].y);
			CHECK_EQ_INT(out[16], colors[ci].u);
			CHECK_EQ_INT(out[17], colors[ci].v);
		}
	}

	/* NV12 chroma averages each 2x2 block: a red top row over a blue bottom
	   row gives U=(102+240+1)/2=171 and V=(240+118+1)/2=179 on the shared UV
	   row, with luma rows red (63) and blue (32). */
	{
		uint8_t rb[2 * 2 * 4];
		uint8_t redPx[4] = {255, 0, 0, 255};
		uint8_t bluePx[4] = {0, 0, 255, 255};
		memcpy(rb, redPx, 4);
		memcpy(rb + 4, redPx, 4);
		memcpy(rb + 8, bluePx, 4);
		memcpy(rb + 12, bluePx, 4);
		uint8_t nv2[6];
		memset(nv2, 0xAA, sizeof(nv2));
		vircam_render(rb, 2, 2, 8, 0, nv2, 2, 2, VIRCAM_NV12);
		CHECK_EQ_INT(nv2[0], 63);
		CHECK_EQ_INT(nv2[1], 63);
		CHECK_EQ_INT(nv2[2], 32);
		CHECK_EQ_INT(nv2[3], 32);
		CHECK_EQ_INT(nv2[4], 171);
		CHECK_EQ_INT(nv2[5], 179);
	}

	/* NV12 chroma follows each column pair across the row, not just the first
	   pair: an 8x2 frame with red on the left half and green on the right half
	   must keep red chroma (U=102, V=240) on the left pairs and green chroma
	   (U=42, V=26) on the right pairs, on both UV rows. */
	{
		uint8_t lr[8 * 2 * 4];
		for (int y = 0; y < 2; y++) {
			for (int x = 0; x < 8; x++) {
				uint8_t *p = lr + (y * 8 + x) * 4;
				if (x < 4) {
					p[0] = 255;
					p[1] = 0;
					p[2] = 0;
				} else {
					p[0] = 0;
					p[1] = 255;
					p[2] = 0;
				}
				p[3] = 255;
			}
		}
		uint8_t nvlr[8 * 2 * 3 / 2];
		memset(nvlr, 0xAA, sizeof(nvlr));
		vircam_render(lr, 8, 2, 32, 0, nvlr, 8, 2, VIRCAM_NV12);
		const int wantU[4] = {102, 102, 42, 42};
		const int wantV[4] = {240, 240, 26, 26};
		bool chromaOk = true;
		for (int i = 0; i < 4; i++) {
			chromaOk = chromaOk && nvlr[16 + i * 2] == wantU[i];
			chromaOk = chromaOk && nvlr[16 + i * 2 + 1] == wantV[i];
		}
		CHECK(chromaOk);
	}

	/* Bilinear scaling of a non-uniform 4x1 grey ramp {0,85,170,255} into
	   8x2: the 16.16 source positions clamp at both edges and interpolate
	   with 8-bit weights 64/192, so the luma row pins map_coord, the
	   rounding and the resample_row interpolation (grey keeps U/V = 128). */
	{
		const uint8_t ramp[4] = {0, 85, 170, 255};
		uint8_t src4[4 * 1 * 4];
		for (int x = 0; x < 4; x++) {
			src4[x * 4 + 0] = ramp[x];
			src4[x * 4 + 1] = ramp[x];
			src4[x * 4 + 2] = ramp[x];
			src4[x * 4 + 3] = 255;
		}
		const uint8_t wantY[8] = {16, 34, 71, 107, 144, 180, 217, 235};
		uint8_t scaled[8 * 2 * 3 / 2];
		memset(scaled, 0xAA, sizeof(scaled));
		vircam_render(src4, 4, 1, 16, 0, scaled, 8, 2, VIRCAM_NV12);
		bool rampOk = true;
		for (int y = 0; y < 2; y++)
			for (int x = 0; x < 8; x++)
				rampOk = rampOk && scaled[y * 8 + x] == wantY[x];
		for (int i = 0; i < 8; i++)
			rampOk = rampOk && scaled[16 + i] == 128;
		CHECK(rampOk);

		uint8_t yuy[8 * 2 * 2];
		memset(yuy, 0xAA, sizeof(yuy));
		vircam_render(src4, 4, 1, 16, 0, yuy, 8, 2, VIRCAM_YUY2);
		bool yuyOk = true;
		for (int y = 0; y < 2; y++) {
			for (int x = 0; x < 8; x += 2) {
				yuyOk = yuyOk && yuy[(y * 8 + x) * 2] == wantY[x];
				yuyOk = yuyOk && yuy[(y * 8 + x) * 2 + 1] == 128;
				yuyOk = yuyOk && yuy[(y * 8 + x) * 2 + 2] == wantY[x + 1];
				yuyOk = yuyOk && yuy[(y * 8 + x) * 2 + 3] == 128;
			}
		}
		CHECK(yuyOk);
	}

	/* Vertical bilinear scaling: four grey rows {0,100,160,240} into 2x2
	   samples rows 0/1 (weight 128 each), giving grey 50 and grey 200. Grey
	   keeps U/V = 128; Y = ((220*grey + 128) >> 8) + 16. */
	{
		const uint8_t rows[4] = {0, 100, 160, 240};
		uint8_t src[4 * 4 * 4];
		for (int y = 0; y < 4; y++) {
			for (int x = 0; x < 4; x++) {
				uint8_t *p = src + (y * 4 + x) * 4;
				p[0] = rows[y];
				p[1] = rows[y];
				p[2] = rows[y];
				p[3] = 255;
			}
		}
		uint8_t down[2 * 2 * 3 / 2];
		memset(down, 0xAA, sizeof(down));
		vircam_render(src, 4, 4, 16, 0, down, 2, 2, VIRCAM_NV12);
		CHECK_EQ_INT(down[0], 59);  /* grey 50 */
		CHECK_EQ_INT(down[1], 59);
		CHECK_EQ_INT(down[2], 188); /* grey 200 */
		CHECK_EQ_INT(down[3], 188);
		CHECK_EQ_INT(down[4], 128);
		CHECK_EQ_INT(down[5], 128);
	}

	/* Source rows are read at src_stride, not tightly packed: the same grey
	   ramp stored with a 16-byte gap between rows (filled 0xFF) must scale
	   identically into 8x4. */
	{
		const uint8_t ramp[4] = {0, 85, 170, 255};
		const int stride = 32;
		uint8_t padded[2 * 32];
		memset(padded, 0xFF, sizeof(padded));
		for (int y = 0; y < 2; y++) {
			for (int x = 0; x < 4; x++) {
				uint8_t *p = padded + y * stride + x * 4;
				p[0] = ramp[x];
				p[1] = ramp[x];
				p[2] = ramp[x];
				p[3] = 255;
			}
		}
		const uint8_t wantY[8] = {16, 34, 71, 107, 144, 180, 217, 235};
		uint8_t out[8 * 4 * 3 / 2];
		memset(out, 0xAA, sizeof(out));
		vircam_render(padded, 4, 2, stride, 0, out, 8, 4, VIRCAM_NV12);
		bool strideOk = true;
		for (int y = 0; y < 4; y++)
			for (int x = 0; x < 8; x++)
				strideOk = strideOk && out[y * 8 + x] == wantY[x];
		for (int i = 0; i < 16; i++)
			strideOk = strideOk && out[32 + i] == 128;
		CHECK(strideOk);
	}

	/* Letterboxing RGB24 and YUY2: a 4x2 picture (red top row, green bottom
	   row) into 8x8 is scaled to 8x4 and centred at rows 2..5, so the
	   bottom-up RGB24 rows and the YUY2 chroma must both keep the offset. */
	{
		uint8_t rg[4 * 2 * 4];
		for (int i = 0; i < 8; i++) {
			uint8_t *p = rg + i * 4;
			p[0] = i < 4 ? 255 : 0;
			p[1] = i < 4 ? 0 : 255;
			p[2] = 0;
			p[3] = 255;
		}
		uint8_t rgbBox[8 * 8 * 3];
		memset(rgbBox, 0xAA, sizeof(rgbBox));
		vircam_render(rg, 4, 2, 16, 0, rgbBox, 8, 8, VIRCAM_RGB24);
		/* Memory row 0 is frame row 7 (black pad), row 2 is frame row 5
		   (green), row 4 is frame row 3 (red/green blend), row 7 is frame
		   row 0 (black pad). */
		bool rgbBoxOk = true;
		for (int i = 0; i < 8 * 3; i++) {
			rgbBoxOk = rgbBoxOk && rgbBox[i] == 0;                 /* row 0 */
			rgbBoxOk = rgbBoxOk && rgbBox[7 * 8 * 3 + i] == 0;     /* row 7 */
		}
		for (int x = 0; x < 8; x++) {
			const uint8_t *green = rgbBox + (2 * 8 + x) * 3;
			rgbBoxOk = rgbBoxOk && green[0] == 0 && green[1] == 255 && green[2] == 0;
			/* frame row 3: 0.75 red + 0.25 green = RGB(191,64,0), BGR in memory */
			const uint8_t *blend = rgbBox + (4 * 8 + x) * 3;
			rgbBoxOk = rgbBoxOk && blend[0] == 0 && blend[1] == 64 && blend[2] == 191;
		}
		CHECK(rgbBoxOk);

		uint8_t yuyBox[8 * 8 * 2];
		memset(yuyBox, 0xAA, sizeof(yuyBox));
		vircam_render(rg, 4, 2, 16, 0, yuyBox, 8, 8, VIRCAM_YUY2);
		bool yuyBoxOk = true;
		for (int x = 0; x < 8; x += 2) {
			for (int i = 0; i < 2; i++) { /* pad rows 0, 1 and 6, 7 */
				const uint8_t *p0 = yuyBox + (i * 8 + x) * 2;
				const uint8_t *p1 = yuyBox + ((6 + i) * 8 + x) * 2;
				yuyBoxOk = yuyBoxOk && p0[0] == 16 && p0[1] == 128 && p0[2] == 16 && p0[3] == 128;
				yuyBoxOk = yuyBoxOk && p1[0] == 16 && p1[1] == 128 && p1[2] == 16 && p1[3] == 128;
			}
			/* Row 2 is pure red (Y=63, U=102, V=240); row 5 is pure green
			   (Y=172, U=42, V=26). */
			const uint8_t *red = yuyBox + (2 * 8 + x) * 2;
			yuyBoxOk = yuyBoxOk && red[0] == 63 && red[1] == 102 && red[2] == 63 && red[3] == 240;
			const uint8_t *green = yuyBox + (5 * 8 + x) * 2;
			yuyBoxOk = yuyBoxOk && green[0] == 172 && green[1] == 42 && green[2] == 172 && green[3] == 26;
		}
		CHECK(yuyBoxOk);
	}

	/* RGB24 is bottom-up B,G,R: top row white, bottom row black. */
	uint8_t two[2 * 2 * 4];
	uint8_t white[4] = {255, 255, 255, 255};
	uint8_t black[4] = {0, 0, 0, 255};
	memcpy(two, white, 4);
	memcpy(two + 4, white, 4);
	memcpy(two + 8, black, 4);
	memcpy(two + 12, black, 4);
	uint8_t rgb24[2 * 2 * 3];
	memset(rgb24, 0xAA, sizeof(rgb24));
	vircam_render(two, 2, 2, 8, 0, rgb24, 2, 2, VIRCAM_RGB24);
	for (int i = 0; i < 3; i++) {
		CHECK_EQ_INT(rgb24[i], 0);         /* first row in memory = bottom (black) */
		CHECK_EQ_INT(rgb24[6 + i], 255);   /* second row = top (white) */
	}
	/* Red 2x2 -> RGB24: memory holds B,G,R. */
	uint8_t red2[2 * 2 * 4];
	for (int i = 0; i < 4; i++) {
		red2[i * 4] = 255;
		red2[i * 4 + 1] = 0;
		red2[i * 4 + 2] = 0;
		red2[i * 4 + 3] = 255;
	}
	memset(rgb24, 0xAA, sizeof(rgb24));
	vircam_render(red2, 2, 2, 8, 0, rgb24, 2, 2, VIRCAM_RGB24);
	CHECK_EQ_INT(rgb24[0], 0);
	CHECK_EQ_INT(rgb24[1], 0);
	CHECK_EQ_INT(rgb24[2], 255);
	CHECK_EQ_INT(rgb24[3], 0);
	CHECK_EQ_INT(rgb24[4], 0);
	CHECK_EQ_INT(rgb24[5], 255);

	/* Letterboxing: 4x2 red into 8x8 NV12 -> rows 0..1 and 6..7 black, 2..5 red. */
	uint8_t lsrc[4 * 2 * 4];
	for (int i = 0; i < 8; i++) {
		lsrc[i * 4] = 255;
		lsrc[i * 4 + 1] = 0;
		lsrc[i * 4 + 2] = 0;
		lsrc[i * 4 + 3] = 255;
	}
	uint8_t box[8 * 8 * 3 / 2];
	memset(box, 0xAA, sizeof(box));
	vircam_render(lsrc, 4, 2, 16, 0, box, 8, 8, VIRCAM_NV12);
	bool boxOk = true;
	for (int y = 0; y < 8; y++) {
		int wantY = (y >= 2 && y < 6) ? 63 : 16;
		for (int x = 0; x < 8; x++)
			boxOk = boxOk && box[y * 8 + x] == wantY;
	}
	for (int row = 0; row < 4; row++) {
		int wantU = (row == 1 || row == 2) ? 102 : 128;
		int wantV = (row == 1 || row == 2) ? 240 : 128;
		for (int x = 0; x < 8; x += 2) {
			boxOk = boxOk && box[64 + row * 8 + x] == wantU;
			boxOk = boxOk && box[64 + row * 8 + x + 1] == wantV;
		}
	}
	CHECK(boxOk);

	/* Scaling: a 2x2 solid green picture to 8x8 YUY2 is solid green everywhere. */
	uint8_t g2[2 * 2 * 4];
	memset(g2, 0, sizeof(g2));
	for (int i = 0; i < 4; i++) {
		g2[i * 4 + 1] = 255;
		g2[i * 4 + 3] = 255;
	}
	uint8_t yuy2out[8 * 8 * 2];
	vircam_render(g2, 2, 2, 8, 0, yuy2out, 8, 8, VIRCAM_YUY2);
	CHECK_EQ_INT(yuy2out[0], 172);
	CHECK_EQ_INT(yuy2out[1], 42);
	CHECK_EQ_INT(yuy2out[sizeof(yuy2out) - 2], 172);
	CHECK_EQ_INT(yuy2out[sizeof(yuy2out) - 1], 26);

	/* NV12 source (the producer's pre-scaled, letterboxed picture): BT.709
	   studio red, Y 63 and U/V 102/240. NV12 output is an exact copy. */
	{
		uint8_t src[4 * 4 * 3 / 2];
		for (int i = 0; i < 16; i++)
			src[i] = 63;
		for (int i = 16; i < 24; i += 2) {
			src[i] = 102;
			src[i + 1] = 240;
		}
		uint8_t outNv[4 * 4 * 3 / 2];
		memset(outNv, 0xAA, sizeof(outNv));
		vircam_render_nv12(src, 4, 4, outNv, VIRCAM_NV12);
		CHECK(memcmp(src, outNv, sizeof(src)) == 0);

		/* YUY2: Y0 U Y1 V; both rows of a chroma pair share the same U/V. */
		uint8_t yuy[4 * 4 * 2];
		memset(yuy, 0xAA, sizeof(yuy));
		vircam_render_nv12(src, 4, 4, yuy, VIRCAM_YUY2);
		for (int i = 0; i < 8; i++) {
			CHECK_EQ_INT(yuy[i * 4 + 0], 63);
			CHECK_EQ_INT(yuy[i * 4 + 1], 102);
			CHECK_EQ_INT(yuy[i * 4 + 2], 63);
			CHECK_EQ_INT(yuy[i * 4 + 3], 240);
		}

		/* RGB24: bottom-up B,G,R; red converts back to (255, 0, 0). */
		uint8_t rgb24[4 * 4 * 3];
		memset(rgb24, 0xAA, sizeof(rgb24));
		vircam_render_nv12(src, 4, 4, rgb24, VIRCAM_RGB24);
		for (int i = 0; i < 16; i++) {
			CHECK_EQ_INT(rgb24[i * 3 + 0], 0);
			CHECK_EQ_INT(rgb24[i * 3 + 1], 0);
			CHECK_EQ_INT(rgb24[i * 3 + 2], 255);
		}

		/* Top row white (Y 235), bottom row black (Y 16): the top row is the
		   last row in RGB24 memory. */
		uint8_t wb[4 * 2 * 3 / 2];
		for (int i = 0; i < 4; i++) {
			wb[i] = 235;
			wb[4 + i] = 16;
		}
		for (int i = 8; i < 12; i++)
			wb[i] = 128;
		uint8_t wbRgb[4 * 2 * 3];
		vircam_render_nv12(wb, 4, 2, wbRgb, VIRCAM_RGB24);
		for (int i = 0; i < 12; i++) {
			CHECK_EQ_INT(wbRgb[i], 0);         /* memory row 0 = bottom (black) */
			CHECK_EQ_INT(wbRgb[12 + i], 255);  /* memory row 1 = top (white) */
		}

		/* The BT.709 inverse used by vircam_nv12_to_rgba and the RGB24 path:
		   the forward test colours round-trip. */
		struct {
			int y, u, v;
			int r, g, b;
		} cols[] = {
			{63, 102, 240, 255, 0, 0},    /* red */
			{172, 42, 26, 0, 255, 0},     /* green */
			{32, 240, 118, 0, 0, 255},    /* blue */
			{235, 128, 128, 255, 255, 255}, /* white */
			{219, 16, 138, 255, 255, 0},  /* yellow */
			{188, 154, 16, 0, 255, 255},  /* cyan */
		};
		for (size_t ci = 0; ci < sizeof(cols) / sizeof(cols[0]); ci++) {
			for (int i = 0; i < 16; i++)
				src[i] = (uint8_t)cols[ci].y;
			for (int i = 16; i < 24; i += 2) {
				src[i] = (uint8_t)cols[ci].u;
				src[i + 1] = (uint8_t)cols[ci].v;
			}
			uint8_t rgba[4 * 4 * 4];
			memset(rgba, 0xAA, sizeof(rgba));
			vircam_nv12_to_rgba(src, 4, 4, rgba);
			for (int i = 0; i < 16; i++) {
				CHECK_EQ_INT(rgba[i * 4 + 0], cols[ci].r);
				CHECK_EQ_INT(rgba[i * 4 + 1], cols[ci].g);
				CHECK_EQ_INT(rgba[i * 4 + 2], cols[ci].b);
				CHECK_EQ_INT(rgba[i * 4 + 3], 255);
			}
			uint8_t back[4 * 4 * 3];
			vircam_render_nv12(src, 4, 4, back, VIRCAM_RGB24);
			for (int i = 0; i < 16; i++) {
				CHECK_EQ_INT(back[i * 3 + 0], cols[ci].b);
				CHECK_EQ_INT(back[i * 3 + 1], cols[ci].g);
				CHECK_EQ_INT(back[i * 3 + 2], cols[ci].r);
			}
		}

		/* Odd dimensions and null pointers are ignored. */
		uint8_t junk[64];
		memset(junk, 0x5A, sizeof(junk));
		vircam_render_nv12(src, 3, 4, junk, VIRCAM_NV12);
		vircam_render_nv12(src, 4, 4, junk, VIRCAM_NV12); /* 24 bytes */
		bool untouched = true;
		for (int i = 24; i < 64; i++)
			untouched = untouched && junk[i] == 0x5A;
		CHECK(untouched);
		vircam_nv12_to_rgba(nullptr, 4, 4, junk);
	}
}

/* ---------------------------------------------------------------------- */
/* Part 2: COM filter                                                      */

static void FreeAmMediaTypeFields(AM_MEDIA_TYPE* mt)
{
	if (!mt)
		return;
	if (mt->pbFormat)
		CoTaskMemFree(mt->pbFormat);
	if (mt->pUnk)
		mt->pUnk->Release();
	mt->pbFormat = nullptr;
	mt->pUnk = nullptr;
}

/* Frees a type allocated with CoTaskMemAlloc (GetFormat / GetStreamCaps /
   IEnumMediaTypes::Next). */
static void FreeAmMediaType(AM_MEDIA_TYPE* mt)
{
	if (!mt)
		return;
	FreeAmMediaTypeFields(mt);
	CoTaskMemFree(mt);
}

static bool ValidVideoType(const AM_MEDIA_TYPE* pmt)
{
	if (!pmt || !pmt->pbFormat)
		return false;
	if (!IsEqualGUID(pmt->majortype, MEDIATYPE_Video))
		return false;
	if (!IsEqualGUID(pmt->formattype, FORMAT_VideoInfo))
		return false;
	if (pmt->cbFormat < sizeof(VIDEOINFOHEADER))
		return false;
	return IsEqualGUID(pmt->subtype, MEDIASUBTYPE_NV12) || IsEqualGUID(pmt->subtype, MEDIASUBTYPE_YUY2) ||
	       IsEqualGUID(pmt->subtype, MEDIASUBTYPE_RGB24);
}

static AM_MEDIA_TYPE MakeFormat(int width, int height, REFERENCE_TIME avg, const GUID& subtype)
{
	AM_MEDIA_TYPE mt;
	ZeroMemory(&mt, sizeof(mt));
	mt.majortype = MEDIATYPE_Video;
	mt.subtype = subtype;
	mt.bFixedSizeSamples = TRUE;
	mt.bTemporalCompression = FALSE;
	mt.lSampleSize = width * height * 3 / 2;
	mt.formattype = FORMAT_VideoInfo;
	mt.cbFormat = sizeof(VIDEOINFOHEADER);
	VIDEOINFOHEADER* vih = (VIDEOINFOHEADER*)CoTaskMemAlloc(sizeof(VIDEOINFOHEADER));
	ZeroMemory(vih, sizeof(*vih));
	vih->AvgTimePerFrame = avg;
	vih->bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
	vih->bmiHeader.biWidth = width;
	vih->bmiHeader.biHeight = height;
	vih->bmiHeader.biPlanes = 1;
	vih->bmiHeader.biBitCount = 12;
	vih->bmiHeader.biCompression = MAKEFOURCC('N', 'V', '1', '2');
	vih->bmiHeader.biSizeImage = mt.lSampleSize;
	mt.pbFormat = (BYTE*)vih;
	return mt;
}

/* Exercises IMediaSample::SetMediaType / GetMediaType on a sample the filter
   handed out: GetMediaType answers S_FALSE when no type is set, returns a deep
   copy (not the caller's pointer) after SetMediaType, and S_FALSE again after
   clearing. */
static bool ProbeSampleMediaType(IMediaSample* pSample)
{
	AM_MEDIA_TYPE* none = (AM_MEDIA_TYPE*)pSample; /* non-null sentinel */
	bool ok = pSample->GetMediaType(&none) == S_FALSE && none == nullptr;
	AM_MEDIA_TYPE src = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	ok = ok && pSample->SetMediaType(&src) == S_OK;
	AM_MEDIA_TYPE* got = nullptr;
	HRESULT gh = pSample->GetMediaType(&got);
	ok = ok && gh == S_OK && got != nullptr && got != &src && got->pbFormat != nullptr &&
	     got->pbFormat != src.pbFormat && got->cbFormat == src.cbFormat &&
	     memcmp(got->pbFormat, src.pbFormat, src.cbFormat) == 0 &&
	     IsEqualGUID(got->subtype, MEDIASUBTYPE_NV12);
	if (got)
		FreeAmMediaType(got);
	FreeAmMediaTypeFields(&src); /* the sample must have kept its own copy */
	AM_MEDIA_TYPE* got2 = nullptr;
	ok = ok && pSample->GetMediaType(&got2) == S_OK && got2 != nullptr && got2->pbFormat != nullptr &&
	     ((const VIDEOINFOHEADER*)got2->pbFormat)->bmiHeader.biWidth == 64 &&
	     ((const VIDEOINFOHEADER*)got2->pbFormat)->bmiHeader.biHeight == 36;
	if (got2)
		FreeAmMediaType(got2);
	ok = ok && pSample->SetMediaType(nullptr) == S_OK;
	AM_MEDIA_TYPE* gone = (AM_MEDIA_TYPE*)pSample;
	ok = ok && pSample->GetMediaType(&gone) == S_FALSE && gone == nullptr;
	return ok;
}

class FakeInputPin : public IPin, public IMemInputPin {
public:
	struct Sample {
		std::vector<uint8_t> data;
		REFERENCE_TIME start;
		REFERENCE_TIME stop;
		long length;
		long size;
		bool sync;
		bool preroll;
		bool sample2Ok;
		bool mediaTypeNone;
	};

	FakeInputPin()
		: m_ref(1),
		  m_connected(nullptr),
		  m_hasMt(false),
		  m_notified(nullptr),
		  m_allocatorNotified(false),
		  m_newSegmentCalls(0),
		  m_beginFlushCalls(0),
		  m_endFlushCalls(0),
		  m_disconnectCalls(0),
		  m_receiveConnectionCalls(0),
		  m_receiveCalls(0),
		  m_receiveFailCalls(0),
		  m_failReceive(0),
		  m_holdSamples(false),
		  m_returnNotified(false),
		  m_injectedAlloc(nullptr),
		  m_probeMediaType(false),
		  m_mediaTypeProbed(false),
		  m_mediaTypeOk(false),
		  m_acceptReadOnly(false),
		  m_ownerFilter(nullptr)
	{
		InitializeCriticalSection(&m_cs);
		ZeroMemory(&m_mt, sizeof(m_mt));
	}

	~FakeInputPin()
	{
		ReleaseHeld();
		if (m_connected)
			m_connected->Release();
		if (m_notified)
			m_notified->Release();
		if (m_injectedAlloc)
			m_injectedAlloc->Release();
		if (m_mt.pbFormat)
			CoTaskMemFree(m_mt.pbFormat);
		if (m_mt.pUnk)
			m_mt.pUnk->Release();
		DeleteCriticalSection(&m_cs);
	}

	/* IUnknown */
	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IPin))) {
			*ppv = static_cast<IPin*>(this);
			AddRef();
			return S_OK;
		}
		if (IsEqualIID(riid, __uuidof(IMemInputPin))) {
			*ppv = static_cast<IMemInputPin*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override
	{
		LONG n = InterlockedDecrement(&m_ref);
		if (n == 0) {
			delete this;
			return 0;
		}
		return (ULONG)n;
	}

	/* IPin */
	HRESULT STDMETHODCALLTYPE Connect(IPin*, const AM_MEDIA_TYPE*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE ReceiveConnection(IPin* pConnector, const AM_MEDIA_TYPE* pmt) override
	{
		if (!pConnector || !pmt)
			return E_POINTER;
		EnterCriticalSection(&m_cs);
		m_receiveConnectionCalls++;
		if (m_connected) {
			LeaveCriticalSection(&m_cs);
			return VFW_E_ALREADY_CONNECTED;
		}
		if (!ValidVideoType(pmt)) {
			LeaveCriticalSection(&m_cs);
			return VFW_E_TYPE_NOT_ACCEPTED;
		}
		m_mt = *pmt;
		m_mt.pUnk = nullptr;
		m_mt.pbFormat = (BYTE*)CoTaskMemAlloc(pmt->cbFormat);
		if (!m_mt.pbFormat) {
			LeaveCriticalSection(&m_cs);
			return E_OUTOFMEMORY;
		}
		memcpy(m_mt.pbFormat, pmt->pbFormat, pmt->cbFormat);
		m_hasMt = true;
		m_connected = pConnector;
		m_connected->AddRef();
		LeaveCriticalSection(&m_cs);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Disconnect() override
	{
		EnterCriticalSection(&m_cs);
		m_disconnectCalls++;
		bool was = m_connected != nullptr;
		if (m_connected) {
			m_connected->Release();
			m_connected = nullptr;
		}
		if (m_mt.pbFormat) {
			CoTaskMemFree(m_mt.pbFormat);
			m_mt.pbFormat = nullptr;
		}
		m_hasMt = false;
		LeaveCriticalSection(&m_cs);
		return was ? S_OK : S_FALSE;
	}
	HRESULT STDMETHODCALLTYPE ConnectedTo(IPin** ppPin) override
	{
		if (!ppPin)
			return E_POINTER;
		EnterCriticalSection(&m_cs);
		if (!m_connected) {
			*ppPin = nullptr;
			LeaveCriticalSection(&m_cs);
			return VFW_E_NOT_CONNECTED;
		}
		*ppPin = m_connected;
		m_connected->AddRef();
		LeaveCriticalSection(&m_cs);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE ConnectionMediaType(AM_MEDIA_TYPE* pmt) override
	{
		if (!pmt)
			return E_POINTER;
		EnterCriticalSection(&m_cs);
		if (!m_hasMt) {
			LeaveCriticalSection(&m_cs);
			return VFW_E_NOT_CONNECTED;
		}
		*pmt = m_mt;
		pmt->pUnk = nullptr;
		pmt->pbFormat = (BYTE*)CoTaskMemAlloc(m_mt.cbFormat);
		if (!pmt->pbFormat) {
			LeaveCriticalSection(&m_cs);
			return E_OUTOFMEMORY;
		}
		memcpy(pmt->pbFormat, m_mt.pbFormat, m_mt.cbFormat);
		LeaveCriticalSection(&m_cs);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE QueryPinInfo(PIN_INFO* pInfo) override
	{
		if (!pInfo)
			return E_POINTER;
		pInfo->pFilter = m_ownerFilter;
		if (m_ownerFilter)
			m_ownerFilter->AddRef();
		pInfo->dir = PINDIR_INPUT;
		wcsncpy_s(pInfo->achName, L"Input", _TRUNCATE);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE QueryDirection(PIN_DIRECTION* pPinDir) override
	{
		if (!pPinDir)
			return E_POINTER;
		*pPinDir = PINDIR_INPUT;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE QueryId(LPWSTR* Id) override
	{
		if (!Id)
			return E_POINTER;
		size_t n = 6; /* "Input" + NUL */
		*Id = (LPWSTR)CoTaskMemAlloc(n * sizeof(wchar_t));
		if (!*Id)
			return E_OUTOFMEMORY;
		wcscpy_s(*Id, n, L"Input");
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE QueryAccept(const AM_MEDIA_TYPE* pmt) override
	{
		return ValidVideoType(pmt) ? S_OK : S_FALSE;
	}
	HRESULT STDMETHODCALLTYPE EnumMediaTypes(IEnumMediaTypes** ppEnum) override
	{
		if (ppEnum)
			*ppEnum = nullptr;
		return E_NOTIMPL;
	}
	HRESULT STDMETHODCALLTYPE QueryInternalConnections(IPin**, ULONG* nPin) override
	{
		if (nPin)
			*nPin = 0;
		return E_NOTIMPL;
	}
	HRESULT STDMETHODCALLTYPE EndOfStream() override { return S_OK; }
	HRESULT STDMETHODCALLTYPE BeginFlush() override
	{
		InterlockedIncrement(&m_beginFlushCalls);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE EndFlush() override
	{
		InterlockedIncrement(&m_endFlushCalls);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE NewSegment(REFERENCE_TIME, REFERENCE_TIME, double) override
	{
		InterlockedIncrement(&m_newSegmentCalls);
		return S_OK;
	}

	/* IMemInputPin */
	HRESULT STDMETHODCALLTYPE GetAllocator(IMemAllocator** ppAllocator) override
	{
		if (!ppAllocator)
			return E_POINTER;
		*ppAllocator = nullptr;
		EnterCriticalSection(&m_cs);
		IMemAllocator* a = nullptr;
		if (m_returnNotified && m_notified) {
			a = m_notified;
			a->AddRef();
		} else if (m_injectedAlloc) {
			a = m_injectedAlloc;
			a->AddRef();
		}
		LeaveCriticalSection(&m_cs);
		if (!a)
			return VFW_E_NOT_CONNECTED; /* let the filter create its own */
		*ppAllocator = a;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE NotifyAllocator(IMemAllocator* pAllocator, BOOL bReadOnly) override
	{
		if (!pAllocator || (bReadOnly && !m_acceptReadOnly))
			return E_INVALIDARG;
		EnterCriticalSection(&m_cs);
		if (m_notified)
			m_notified->Release();
		m_notified = pAllocator;
		m_notified->AddRef();
		m_allocatorNotified = true;
		LeaveCriticalSection(&m_cs);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetAllocatorRequirements(ALLOCATOR_PROPERTIES*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE Receive(IMediaSample* pSample) override
	{
		if (!pSample)
			return E_POINTER;
		InterlockedIncrement(&m_receiveCalls);
		if (InterlockedCompareExchange(&m_failReceive, 0, 0) != 0) {
			InterlockedIncrement(&m_receiveFailCalls);
			return E_FAIL;
		}
		BYTE* p = nullptr;
		if (FAILED(pSample->GetPointer(&p)) || !p)
			return E_POINTER;
		long len = pSample->GetActualDataLength();
		long size = pSample->GetSize();
		if (len < 0 || len > size)
			return E_FAIL;
		/* A sample handed out by the filter carries no media type until the
		   peer sets one: GetMediaType must answer S_FALSE (not a failure). */
		AM_MEDIA_TYPE* mt = (AM_MEDIA_TYPE*)pSample; /* non-null sentinel */
		HRESULT mhr = pSample->GetMediaType(&mt);
		bool mediaTypeNone = mhr == S_FALSE && mt == nullptr;
		if (mhr == S_OK && mt)
			FreeAmMediaType(mt);
		if (m_probeMediaType && !m_mediaTypeProbed) {
			m_mediaTypeProbed = true;
			m_mediaTypeOk = ProbeSampleMediaType(pSample);
		}
		Sample s;
		s.data.assign(p, p + len);
		s.length = len;
		s.size = size;
		s.mediaTypeNone = mediaTypeNone;
		pSample->GetTime(&s.start, &s.stop);
		s.sync = pSample->IsSyncPoint() == S_OK;
		s.preroll = pSample->IsPreroll() == S_OK;
		s.sample2Ok = false;
		IMediaSample2* s2 = nullptr;
		if (SUCCEEDED(pSample->QueryInterface(__uuidof(IMediaSample2), (void**)&s2)) && s2) {
			AM_SAMPLE2_PROPERTIES props;
			ZeroMemory(&props, sizeof(props));
			if (SUCCEEDED(s2->GetProperties(sizeof(props), (BYTE*)&props))) {
				s.sample2Ok = props.cbData == sizeof(AM_SAMPLE2_PROPERTIES) &&
				              props.tStart == s.start && props.tStop == s.stop &&
				              props.cbBuffer == size && props.lActual == len &&
				              (props.dwSampleFlags & AM_SAMPLE_TIMEVALID) != 0 &&
				              (props.dwSampleFlags & AM_SAMPLE_ENDOFSTREAM) == 0;
			}
			s2->Release();
		}
		EnterCriticalSection(&m_cs);
		m_samples.push_back(std::move(s));
		if (m_holdSamples) {
			pSample->AddRef();
			m_held.push_back(pSample);
		}
		LeaveCriticalSection(&m_cs);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE ReceiveMultiple(IMediaSample** pSamples, long nSamples, long* nProcessed) override
	{
		long n = 0;
		for (long i = 0; i < nSamples; i++) {
			if (FAILED(Receive(pSamples[i])))
				break;
			n++;
		}
		if (nProcessed)
			*nProcessed = n;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE ReceiveCanBlock() override { return S_OK; }

	/* Test accessors */
	size_t SampleCount()
	{
		EnterCriticalSection(&m_cs);
		size_t n = m_samples.size();
		LeaveCriticalSection(&m_cs);
		return n;
	}
	Sample SampleAt(size_t i)
	{
		EnterCriticalSection(&m_cs);
		Sample s;
		if (i < m_samples.size())
			s = m_samples[i];
		LeaveCriticalSection(&m_cs);
		return s;
	}
	/* Index of the first non-preroll sample at or after index from whose
	   start is at least minStart, and the sample count, read under one lock.
	   The worker may skip ahead when it falls behind, so the first running
	   sample is not guaranteed to start exactly at the Run start time. */
	size_t FirstRunningFrom(REFERENCE_TIME minStart, size_t from, size_t* count)
	{
		EnterCriticalSection(&m_cs);
		size_t found = m_samples.size();
		for (size_t i = from; i < m_samples.size(); i++) {
			if (!m_samples[i].preroll && m_samples[i].start >= minStart) {
				found = i;
				break;
			}
		}
		*count = m_samples.size();
		LeaveCriticalSection(&m_cs);
		return found;
	}
	bool IsConnected()
	{
		EnterCriticalSection(&m_cs);
		bool c = m_connected != nullptr;
		LeaveCriticalSection(&m_cs);
		return c;
	}
	bool ConnectedToPin(IPin* pin)
	{
		EnterCriticalSection(&m_cs);
		bool c = m_connected == pin;
		LeaveCriticalSection(&m_cs);
		return c;
	}
	IMemAllocator* CopyNotifiedAllocator()
	{
		EnterCriticalSection(&m_cs);
		IMemAllocator* a = m_notified;
		if (a)
			a->AddRef();
		LeaveCriticalSection(&m_cs);
		return a;
	}
	bool AllocatorNotified()
	{
		EnterCriticalSection(&m_cs);
		bool c = m_allocatorNotified;
		LeaveCriticalSection(&m_cs);
		return c;
	}
	bool MediaSubtype(GUID* out)
	{
		EnterCriticalSection(&m_cs);
		bool ok = m_hasMt;
		if (ok && out)
			*out = m_mt.subtype;
		LeaveCriticalSection(&m_cs);
		return ok;
	}
	long DisconnectCalls() { return m_disconnectCalls; }
	long NewSegmentCalls() { return InterlockedCompareExchange(&m_newSegmentCalls, 0, 0); }
	long BeginFlushCalls() { return InterlockedCompareExchange(&m_beginFlushCalls, 0, 0); }
	long EndFlushCalls() { return InterlockedCompareExchange(&m_endFlushCalls, 0, 0); }
	long ReceiveCalls() { return InterlockedCompareExchange(&m_receiveCalls, 0, 0); }
	long ReceiveFailCalls() { return InterlockedCompareExchange(&m_receiveFailCalls, 0, 0); }
	bool MediaTypeOk()
	{
		EnterCriticalSection(&m_cs);
		bool ok = m_mediaTypeOk;
		LeaveCriticalSection(&m_cs);
		return ok;
	}
	void SetReceiveFail(bool fail) { InterlockedExchange(&m_failReceive, fail ? 1 : 0); }
	void SetHoldSamples(bool hold)
	{
		EnterCriticalSection(&m_cs);
		m_holdSamples = hold;
		LeaveCriticalSection(&m_cs);
	}
	void SetProbeMediaType(bool probe)
	{
		EnterCriticalSection(&m_cs);
		m_probeMediaType = probe;
		LeaveCriticalSection(&m_cs);
	}
	void SetReturnNotified(bool ret)
	{
		EnterCriticalSection(&m_cs);
		m_returnNotified = ret;
		LeaveCriticalSection(&m_cs);
	}
	/* The Smart Tee announces the allocator it shares between its outputs as
	   read-only. */
	void SetAcceptReadOnly(bool accept) { m_acceptReadOnly = accept; }
	/* The owning filter, reported through QueryPinInfo while the pin lives in
	   a real filter graph. Not reference counted: the filter owns the pin. */
	void SetOwnerFilter(IBaseFilter* owner) { m_ownerFilter = owner; }
	void InjectAllocator(IMemAllocator* alloc)
	{
		if (alloc)
			alloc->AddRef();
		EnterCriticalSection(&m_cs);
		if (m_injectedAlloc)
			m_injectedAlloc->Release();
		m_injectedAlloc = alloc;
		LeaveCriticalSection(&m_cs);
	}
	/* Releases every sample the pin kept with SetHoldSamples(true). */
	void ReleaseHeld()
	{
		std::vector<IMediaSample*> held;
		EnterCriticalSection(&m_cs);
		held.swap(m_held);
		LeaveCriticalSection(&m_cs);
		for (IMediaSample* s : held)
			s->Release();
	}

private:
	LONG m_ref;
	CRITICAL_SECTION m_cs;
	IPin* m_connected;
	AM_MEDIA_TYPE m_mt;
	bool m_hasMt;
	IMemAllocator* m_notified;
	bool m_allocatorNotified;
	LONG m_newSegmentCalls;
	LONG m_beginFlushCalls;
	LONG m_endFlushCalls;
	LONG m_disconnectCalls;
	LONG m_receiveConnectionCalls;
	LONG m_receiveCalls;
	LONG m_receiveFailCalls;
	LONG m_failReceive;
	bool m_holdSamples;
	bool m_returnNotified;
	IMemAllocator* m_injectedAlloc;
	bool m_probeMediaType;
	bool m_mediaTypeProbed;
	bool m_mediaTypeOk;
	bool m_acceptReadOnly;
	IBaseFilter* m_ownerFilter;
	std::vector<Sample> m_samples;
	std::vector<IMediaSample*> m_held;
};

/* A fake IFilterGraph that only counts references: the filter must store the
   graph without AddRef (the graph owns its filters) and only hand out a
   reference from QueryFilterInfo. */
static LONG g_fakeGraphAlive = 0;

class FakeFilterGraph : public IFilterGraph {
public:
	FakeFilterGraph() : m_ref(1) { InterlockedIncrement(&g_fakeGraphAlive); }
	~FakeFilterGraph() { InterlockedDecrement(&g_fakeGraphAlive); }
	LONG RefCount() { return InterlockedCompareExchange(&m_ref, 0, 0); }

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IFilterGraph))) {
			*ppv = static_cast<IFilterGraph*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override
	{
		LONG n = InterlockedDecrement(&m_ref);
		if (n == 0) {
			delete this;
			return 0;
		}
		return (ULONG)n;
	}
	HRESULT STDMETHODCALLTYPE AddFilter(IBaseFilter*, LPCWSTR) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE RemoveFilter(IBaseFilter*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE EnumFilters(IEnumFilters**) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE FindFilterByName(LPCWSTR, IBaseFilter**) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE ConnectDirect(IPin*, IPin*, const AM_MEDIA_TYPE*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE Reconnect(IPin*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE Disconnect(IPin*) override { return E_NOTIMPL; }
	HRESULT STDMETHODCALLTYPE SetDefaultSyncSource() override { return E_NOTIMPL; }

private:
	LONG m_ref;
};

/* A peer-owned allocator and sample, used to exercise the paths where the
   downstream pin supplies its own IMemAllocator: its Decommit does not wake a
   blocked GetBuffer (no such contract exists), so the filter must never block
   indefinitely in it. */
class HoldAllocator;

class HoldSample : public IMediaSample {
public:
	HoldSample(HoldAllocator* alloc, LONG size)
		: m_ref(1), m_alloc(alloc), m_buffer((size_t)(size > 0 ? size : 1)), m_actual(0), m_start(0), m_stop(0),
		  m_sync(false), m_preroll(false), m_disc(false)
	{
	}

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IMediaSample))) {
			*ppv = static_cast<IMediaSample*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override;

	HRESULT STDMETHODCALLTYPE GetPointer(BYTE** ppBuffer) override
	{
		if (!ppBuffer)
			return E_POINTER;
		*ppBuffer = m_buffer.data();
		return S_OK;
	}
	long STDMETHODCALLTYPE GetSize() override { return (long)m_buffer.size(); }
	HRESULT STDMETHODCALLTYPE GetTime(REFERENCE_TIME* s, REFERENCE_TIME* e) override
	{
		if (s)
			*s = m_start;
		if (e)
			*e = m_stop;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE SetTime(REFERENCE_TIME* s, REFERENCE_TIME* e) override
	{
		if (s)
			m_start = *s;
		if (e)
			m_stop = *e;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE IsSyncPoint() override { return m_sync ? S_OK : S_FALSE; }
	HRESULT STDMETHODCALLTYPE SetSyncPoint(BOOL b) override
	{
		m_sync = b != FALSE;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE IsPreroll() override { return m_preroll ? S_OK : S_FALSE; }
	HRESULT STDMETHODCALLTYPE SetPreroll(BOOL b) override
	{
		m_preroll = b != FALSE;
		return S_OK;
	}
	long STDMETHODCALLTYPE GetActualDataLength() override { return m_actual; }
	HRESULT STDMETHODCALLTYPE SetActualDataLength(long len) override
	{
		if (len < 0 || len > (long)m_buffer.size())
			return E_INVALIDARG;
		m_actual = len;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetMediaType(AM_MEDIA_TYPE** pp) override
	{
		if (!pp)
			return E_POINTER;
		*pp = nullptr;
		return S_FALSE;
	}
	HRESULT STDMETHODCALLTYPE SetMediaType(AM_MEDIA_TYPE*) override { return S_OK; }
	HRESULT STDMETHODCALLTYPE IsDiscontinuity() override { return m_disc ? S_OK : S_FALSE; }
	HRESULT STDMETHODCALLTYPE SetDiscontinuity(BOOL b) override
	{
		m_disc = b != FALSE;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetMediaTime(LONGLONG* s, LONGLONG* e) override
	{
		if (s)
			*s = 0;
		if (e)
			*e = 0;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE SetMediaTime(LONGLONG*, LONGLONG*) override { return S_OK; }

private:
	friend class HoldAllocator;
	LONG m_ref;
	HoldAllocator* m_alloc;
	std::vector<BYTE> m_buffer;
	long m_actual;
	REFERENCE_TIME m_start, m_stop;
	bool m_sync, m_preroll, m_disc;
};

class HoldAllocator : public IMemAllocator {
public:
	HoldAllocator(LONG buffers, LONG cbBuffer)
		: m_ref(1), m_cBuffers(buffers), m_cbBuffer(cbBuffer), m_committed(true)
	{
		InitializeSRWLock(&m_lock);
		InitializeConditionVariable(&m_cv);
		for (LONG i = 0; i < buffers; i++)
			m_free.push_back(new HoldSample(this, cbBuffer));
	}
	~HoldAllocator()
	{
		for (HoldSample* s : m_free)
			delete s;
	}

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IMemAllocator))) {
			*ppv = static_cast<IMemAllocator*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override
	{
		LONG n = InterlockedDecrement(&m_ref);
		if (n == 0) {
			delete this;
			return 0;
		}
		return (ULONG)n;
	}

	HRESULT STDMETHODCALLTYPE SetProperties(ALLOCATOR_PROPERTIES* pRequest, ALLOCATOR_PROPERTIES* pActual) override
	{
		if (!pRequest)
			return E_POINTER;
		AcquireSRWLockExclusive(&m_lock);
		if (m_committed) {
			ReleaseSRWLockExclusive(&m_lock);
			return VFW_E_ALREADY_COMMITTED;
		}
		m_cBuffers = pRequest->cBuffers > 0 ? pRequest->cBuffers : 1;
		m_cbBuffer = pRequest->cbBuffer;
		ALLOCATOR_PROPERTIES actual;
		actual.cBuffers = m_cBuffers;
		actual.cbBuffer = m_cbBuffer;
		actual.cbAlign = 1;
		actual.cbPrefix = 0;
		ReleaseSRWLockExclusive(&m_lock);
		if (pActual)
			*pActual = actual;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetProperties(ALLOCATOR_PROPERTIES* pProps) override
	{
		if (!pProps)
			return E_POINTER;
		AcquireSRWLockShared(&m_lock);
		pProps->cBuffers = m_cBuffers;
		pProps->cbBuffer = m_cbBuffer;
		pProps->cbAlign = 1;
		pProps->cbPrefix = 0;
		ReleaseSRWLockShared(&m_lock);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Commit() override
	{
		AcquireSRWLockExclusive(&m_lock);
		m_committed = true;
		ReleaseSRWLockExclusive(&m_lock);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Decommit() override
	{
		/* Deliberately does not wake a waiter: a peer allocator has no wake
		   contract, which is what the filter must not rely on. */
		std::vector<HoldSample*> drop;
		AcquireSRWLockExclusive(&m_lock);
		m_committed = false;
		drop.swap(m_free);
		ReleaseSRWLockExclusive(&m_lock);
		for (HoldSample* s : drop) {
			s->m_alloc = nullptr;
			delete s;
		}
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetBuffer(IMediaSample** ppBuffer, REFERENCE_TIME*, REFERENCE_TIME*, DWORD dwFlags) override
	{
		if (!ppBuffer)
			return E_POINTER;
		*ppBuffer = nullptr;
		AddRef();
		AcquireSRWLockExclusive(&m_lock);
		for (;;) {
			if (!m_committed) {
				ReleaseSRWLockExclusive(&m_lock);
				Release();
				return VFW_E_NOT_COMMITTED;
			}
			if (!m_free.empty()) {
				HoldSample* s = m_free.back();
				m_free.pop_back();
				ReleaseSRWLockExclusive(&m_lock);
				s->m_ref = 1;
				*ppBuffer = s;
				Release();
				return S_OK;
			}
			/* Only the exact NOWAIT flag returns at once; anything else waits
			   for a released buffer (capped at 3 s so a regressed filter fails
			   the test instead of hanging it). */
			if (dwFlags == AM_GBF_NOWAIT) {
				ReleaseSRWLockExclusive(&m_lock);
				Release();
				return VFW_E_TIMEOUT;
			}
			if (!SleepConditionVariableSRW(&m_cv, &m_lock, 3000, 0)) {
				ReleaseSRWLockExclusive(&m_lock);
				Release();
				return VFW_E_TIMEOUT;
			}
		}
	}
	HRESULT STDMETHODCALLTYPE ReleaseBuffer(IMediaSample* pBuffer) override
	{
		if (!pBuffer)
			return E_POINTER;
		pBuffer->Release();
		return S_OK;
	}

	void ReturnSample(HoldSample* s)
	{
		AddRef();
		AcquireSRWLockExclusive(&m_lock);
		if (m_committed) {
			s->m_ref = 1;
			m_free.push_back(s);
			ReleaseSRWLockExclusive(&m_lock);
			WakeAllConditionVariable(&m_cv);
			Release();
			return;
		}
		ReleaseSRWLockExclusive(&m_lock);
		s->m_alloc = nullptr;
		delete s;
		Release();
	}

private:
	friend class HoldSample;
	LONG m_ref;
	SRWLOCK m_lock;
	CONDITION_VARIABLE m_cv;
	LONG m_cBuffers;
	LONG m_cbBuffer;
	bool m_committed;
	std::vector<HoldSample*> m_free;
};

ULONG STDMETHODCALLTYPE HoldSample::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0) {
		if (m_alloc)
			m_alloc->ReturnSample(this);
		else
			delete this;
		return 0;
	}
	return (ULONG)n;
}

/* A fake receiver writing the shared section the C filter reads. */
class FakeSection {
public:
	FakeSection() : m_mapping(nullptr), m_view(nullptr), m_seq(0) {}
	~FakeSection() { Close(); }

	bool Create(uint64_t slot_stride = 0x2400000ull)
	{
		wchar_t name[128];
		swprintf_s(name, L"Local\\MirrPaneVircamTest-%lu-%llu", GetCurrentProcessId(),
		           (unsigned long long)InterlockedIncrement(&g_sectionCounter));
		m_name = name;
		const ULONGLONG size = MIRRPANE_SLOT_DATA_OFFSET + (ULONGLONG)MIRRPANE_SLOT_COUNT * slot_stride; /* header + all slots */
		m_mapping = CreateFileMappingW(INVALID_HANDLE_VALUE, nullptr, PAGE_READWRITE,
		                               (DWORD)(size >> 32), (DWORD)(size & 0xFFFFFFFF), name);
		if (!m_mapping)
			return false;
		m_view = (uint8_t*)MapViewOfFile(m_mapping, FILE_MAP_ALL_ACCESS, 0, 0, 0);
		if (!m_view) {
			CloseHandle(m_mapping);
			m_mapping = nullptr;
			return false;
		}
		struct mirrpane_header* h = Header();
		ZeroMemory(h, sizeof(*h));
		h->magic = MIRRPANE_OBS_MAGIC;
		h->version = MIRRPANE_OBS_VERSION;
		h->header_bytes = MIRRPANE_HEADER_BYTES;
		h->slot_count = MIRRPANE_SLOT_COUNT;
		h->slot_align = MIRRPANE_SLOT_ALIGN;
		h->slot_data_offset = MIRRPANE_SLOT_DATA_OFFSET;
		h->slot_stride = slot_stride;
		h->audio_offset = MIRRPANE_AUDIO_OFFSET;
		h->audio_ring_bytes = MIRRPANE_AUDIO_RING_BYTES;
		h->audio_rate = MIRRPANE_AUDIO_RATE;
		h->audio_channels = MIRRPANE_AUDIO_CHANNELS;
		h->audio_format = MIRRPANE_AUDIO_FORMAT_S16LE;
		h->producer_pid = (uint32_t)GetCurrentProcessId();
		h->generation = 7;
		return true;
	}

	/* Points the filter's section names at this fake: UseLegacy makes it the
	   OBS-section name (the other name points at a nonexistent section),
	   UseDedicated makes it the dedicated virtual-camera section name. Neither
	   ever lets the filter open a real section of a running receiver. */
	void UseLegacy()
	{
		std::wstring missing = m_name + L"-missing";
		SetEnvironmentVariableW(L"MIRRPANE_VIRCAM_SECTION", m_name.c_str());
		SetEnvironmentVariableW(L"MIRRPANE_VCAM_SECTION", missing.c_str());
	}

	void UseDedicated()
	{
		std::wstring missing = m_name + L"-missing";
		SetEnvironmentVariableW(L"MIRRPANE_VCAM_SECTION", m_name.c_str());
		SetEnvironmentVariableW(L"MIRRPANE_VIRCAM_SECTION", missing.c_str());
	}

	/* Makes this section the dedicated name while the legacy name stays as it
	   is (the upgrade test creates the dedicated section mid-stream). */
	void SetDedicatedEnv() { SetEnvironmentVariableW(L"MIRRPANE_VCAM_SECTION", m_name.c_str()); }

	void Close()
	{
		SetEnvironmentVariableW(L"MIRRPANE_VIRCAM_SECTION", nullptr);
		SetEnvironmentVariableW(L"MIRRPANE_VCAM_SECTION", nullptr);
		if (m_view) {
			UnmapViewOfFile(m_view);
			m_view = nullptr;
		}
		if (m_mapping) {
			CloseHandle(m_mapping);
			m_mapping = nullptr;
		}
	}

	struct mirrpane_header* Header() { return (struct mirrpane_header*)m_view; }

	/* Changes the recorded producer pid: a pid of a process that does not
	   exist makes the section look like one left behind by a receiver that
	   exited. */
	void SetProducerPID(uint32_t pid) { Header()->producer_pid = pid; }

	void PublishSolid(uint8_t r, uint8_t g, uint8_t b, int width, int height)
	{
		struct mirrpane_header* h = Header();
		uint8_t* pixels = m_view + MIRRPANE_SLOT_DATA_OFFSET;
		int stride = width * 4;
		for (int y = 0; y < height; y++) {
			uint8_t* row = pixels + (size_t)y * stride;
			for (int x = 0; x < width; x++) {
				row[x * 4 + 0] = r;
				row[x * 4 + 1] = g;
				row[x * 4 + 2] = b;
				row[x * 4 + 3] = 255;
			}
		}
		struct mirrpane_slot* slot = &h->slots[0];
		slot->seq++;
		slot->frame_seq = slot->seq;
		slot->width = (uint32_t)width;
		slot->height = (uint32_t)height;
		slot->stride = (uint32_t)stride;
		slot->format = MIRRPANE_FORMAT_RGBA;
		slot->flags = 0;
		slot->shared_handle = 0;
		m_seq = slot->seq;
		InterlockedExchange64((volatile LONG64*)&h->publish, (LONG64)(m_seq << 2));
	}

	/* Publishes a tightly packed NV12 picture (width*height luma then
	   width*height/2 interleaved chroma) the way the receiver's producer does
	   for a virtual camera request. */
	void PublishNV12(const uint8_t *nv12, int width, int height)
	{
		struct mirrpane_header* h = Header();
		uint8_t* pixels = m_view + MIRRPANE_SLOT_DATA_OFFSET;
		memcpy(pixels, nv12, (size_t)width * height * 3 / 2);
		struct mirrpane_slot* slot = &h->slots[0];
		slot->seq++;
		slot->frame_seq = slot->seq;
		slot->width = (uint32_t)width;
		slot->height = (uint32_t)height;
		slot->stride = (uint32_t)width;
		slot->format = MIRRPANE_FORMAT_NV12;
		slot->flags = MIRRPANE_NV12_COLOR_BT709_STUDIO;
		slot->shared_handle = 0;
		m_seq = slot->seq;
		InterlockedExchange64((volatile LONG64*)&h->publish, (LONG64)(m_seq << 2));
	}

	void PublishNv12Solid(uint8_t y, uint8_t u, uint8_t v, int width, int height)
	{
		std::vector<uint8_t> buf((size_t)width * height * 3 / 2);
		int luma = width * height;
		for (int i = 0; i < luma; i++)
			buf[i] = y;
		for (int i = 0; i < luma / 2; i += 2) {
			buf[luma + i] = u;
			buf[luma + i + 1] = v;
		}
		PublishNV12(buf.data(), width, height);
	}

	void ClearPublish()
	{
		InterlockedExchange64((volatile LONG64*)&Header()->publish, 0);
	}

private:
	static LONG g_sectionCounter;
	HANDLE m_mapping;
	uint8_t* m_view;
	std::wstring m_name;
	uint64_t m_seq;
};

LONG FakeSection::g_sectionCounter = 0;

template <typename F>
static bool WaitUntil(F fn, int timeoutMs)
{
	ULONGLONG start = GetTickCount64();
	for (;;) {
		if (fn())
			return true;
		if (GetTickCount64() - start >= (ULONGLONG)timeoutMs)
			return fn();
		Sleep(2);
	}
}

static void TestComFilter(FakeSection& section)
{
	IClassFactory* factory = nullptr;
	HRESULT hr = DllGetClassObject(kVircamCLSID, __uuidof(IClassFactory), (void**)&factory);
	CHECK_HR(hr);
	if (FAILED(hr) || !factory)
		return;
	CHECK(DllCanUnloadNow() == S_FALSE); /* the factory is a live object */

	IBaseFilter* filter = nullptr;
	CHECK_HR(factory->CreateInstance(nullptr, __uuidof(IBaseFilter), (void**)&filter));
	CHECK(filter != nullptr);
	if (!filter) {
		factory->Release();
		return;
	}
	factory->Release();
	factory = nullptr;
	CHECK(DllCanUnloadNow() == S_FALSE);

	/* GetClassID */
	IPersist* persist = nullptr;
	CHECK_HR(filter->QueryInterface(__uuidof(IPersist), (void**)&persist));
	if (persist) {
		CLSID clsid;
		CHECK_HR(persist->GetClassID(&clsid));
		CHECK(IsEqualCLSID(clsid, kVircamCLSID));
		persist->Release();
	}

	/* EnumPins: exactly one output pin named "Output". */
	IEnumPins* enumPins = nullptr;
	CHECK_HR(filter->EnumPins(&enumPins));
	IPin* pin = nullptr;
	if (enumPins) {
		IPin* pins[2] = {nullptr, nullptr};
		ULONG fetched = 0;
		CHECK_HR(enumPins->Next(1, pins, &fetched));
		CHECK_EQ_INT(fetched, 1);
		pin = pins[0];
		CHECK_EQ_INT(enumPins->Next(1, pins + 1, &fetched), S_FALSE);
		CHECK_EQ_INT(fetched, 0);
		enumPins->Reset();
		CHECK_EQ_INT(enumPins->Skip(0), S_OK);
		CHECK_EQ_INT(enumPins->Skip(1), S_OK);
		CHECK_EQ_INT(enumPins->Skip(0), S_OK);
		CHECK_EQ_INT(enumPins->Skip(1), S_FALSE);
		enumPins->Reset();
		CHECK_EQ_INT(enumPins->Skip(2), S_FALSE);
		CHECK_EQ_INT(enumPins->Next(1, pins + 1, &fetched), S_FALSE);
		CHECK_EQ_INT(fetched, 0);
		enumPins->Reset();
		CHECK_HR(enumPins->Next(1, pins + 1, &fetched));
		CHECK_EQ_INT(fetched, 1);
		if (pins[1])
			pins[1]->Release();
		enumPins->Release();
	}
	CHECK(pin != nullptr);
	if (!pin) {
		filter->Release();
		return;
	}
	PIN_INFO info;
	CHECK_HR(pin->QueryPinInfo(&info));
	if (info.pFilter)
		info.pFilter->Release();
	CHECK(info.dir == PINDIR_OUTPUT);
	CHECK(wcscmp(info.achName, L"Output") == 0);
	PIN_DIRECTION dir;
	CHECK_HR(pin->QueryDirection(&dir));
	CHECK(dir == PINDIR_OUTPUT);
	LPWSTR id = nullptr;
	CHECK_HR(pin->QueryId(&id));
	if (id) {
		CHECK(wcscmp(id, L"Output") == 0);
		CoTaskMemFree(id);
	}
	IPin* found = nullptr;
	CHECK_HR(filter->FindPin(L"Output", &found));
	CHECK(found == pin);
	if (found)
		found->Release();
	CHECK_EQ_INT(filter->FindPin(L"NoSuchPin", &found), VFW_E_NOT_FOUND);

	/* IAMStreamConfig caps. */
	IAMStreamConfig* cfg = nullptr;
	CHECK_HR(pin->QueryInterface(__uuidof(IAMStreamConfig), (void**)&cfg));
	int capCount = 0, capSize = 0;
	if (cfg) {
		CHECK_HR(cfg->GetNumberOfCapabilities(&capCount, &capSize));
		CHECK_EQ_INT(capCount, 18);
		CHECK_EQ_INT(capSize, sizeof(VIDEO_STREAM_CONFIG_CAPS));
		CHECK_HR(cfg->GetNumberOfCapabilities(&capCount, &capSize));
		int sizes[3][2] = {{1920, 1080}, {1280, 720}, {640, 480}};
		const GUID* subtypes[3] = {&MEDIASUBTYPE_NV12, &MEDIASUBTYPE_YUY2, &MEDIASUBTYPE_RGB24};
		REFERENCE_TIME fps[2] = {333333, 166667};
		bool capsOk = true;
		for (int i = 0; i < 18; i++) {
			AM_MEDIA_TYPE* mt = nullptr;
			VIDEO_STREAM_CONFIG_CAPS caps;
			ZeroMemory(&caps, sizeof(caps));
			hr = cfg->GetStreamCaps(i, &mt, (BYTE*)&caps);
			if (FAILED(hr) || !mt) {
				capsOk = false;
				continue;
			}
			const VIDEOINFOHEADER* vih = (const VIDEOINFOHEADER*)mt->pbFormat;
			int fmt = i / 6;
			int si = (i % 6) / 2;
			int fi = i % 2;
			capsOk = capsOk && ValidVideoType(mt);
			capsOk = capsOk && IsEqualGUID(mt->subtype, *subtypes[fmt]);
			capsOk = capsOk && vih->bmiHeader.biWidth == sizes[si][0] && vih->bmiHeader.biHeight == sizes[si][1];
			capsOk = capsOk && vih->AvgTimePerFrame == fps[fi];
			capsOk = capsOk && IsEqualGUID(caps.guid, FORMAT_VideoInfo);
			capsOk = capsOk && caps.MinOutputSize.cx == sizes[si][0] && caps.MaxOutputSize.cy == sizes[si][1];
			capsOk = capsOk && caps.MinFrameInterval == fps[fi] && caps.MaxFrameInterval == fps[fi];
			CHECK(mt->lSampleSize ==
			      vircam_frame_bytes(sizes[si][0], sizes[si][1], fmt == 0 ? VIRCAM_NV12 : (fmt == 1 ? VIRCAM_YUY2 : VIRCAM_RGB24)));
			FreeAmMediaType(mt);
		}
		CHECK(capsOk);
		AM_MEDIA_TYPE* bad = nullptr;
		VIDEO_STREAM_CONFIG_CAPS badCaps;
		CHECK_EQ_INT(cfg->GetStreamCaps(18, &bad, (BYTE*)&badCaps), E_INVALIDARG);
		CHECK_EQ_INT(cfg->GetStreamCaps(-1, &bad, (BYTE*)&badCaps), E_INVALIDARG);

		/* Default format is the first cap (1920x1080 NV12 30 fps). */
		AM_MEDIA_TYPE* def = nullptr;
		CHECK_HR(cfg->GetFormat(&def));
		if (def) {
			const VIDEOINFOHEADER* vih = (const VIDEOINFOHEADER*)def->pbFormat;
			CHECK(IsEqualGUID(def->subtype, MEDIASUBTYPE_NV12));
			CHECK_EQ_INT(vih->bmiHeader.biWidth, 1920);
			CHECK_EQ_INT(vih->bmiHeader.biHeight, 1080);
			CHECK_EQ_INT(vih->AvgTimePerFrame, 333333);
			FreeAmMediaType(def);
		}

		/* SetFormat rejects bad types, accepts a custom even size. */
		AM_MEDIA_TYPE odd = MakeFormat(63, 36, 333333, MEDIASUBTYPE_NV12);
		CHECK_EQ_INT(cfg->SetFormat(&odd), VFW_E_TYPE_NOT_ACCEPTED);
		FreeAmMediaTypeFields(&odd);
		AM_MEDIA_TYPE badSub = MakeFormat(64, 36, 333333, MEDIASUBTYPE_RGB32);
		CHECK_EQ_INT(cfg->SetFormat(&badSub), VFW_E_TYPE_NOT_ACCEPTED);
		FreeAmMediaTypeFields(&badSub);
		AM_MEDIA_TYPE tooFast = MakeFormat(64, 36, 100000, MEDIASUBTYPE_NV12);
		CHECK_EQ_INT(cfg->SetFormat(&tooFast), VFW_E_TYPE_NOT_ACCEPTED);
		FreeAmMediaTypeFields(&tooFast);
		AM_MEDIA_TYPE pref = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
		CHECK_HR(cfg->SetFormat(&pref));
		FreeAmMediaTypeFields(&pref);
		AM_MEDIA_TYPE* after = nullptr;
		CHECK_HR(cfg->GetFormat(&after));
		if (after) {
			const VIDEOINFOHEADER* vih = (const VIDEOINFOHEADER*)after->pbFormat;
			CHECK_EQ_INT(vih->bmiHeader.biWidth, 64);
			CHECK_EQ_INT(vih->bmiHeader.biHeight, 36);
			CHECK_EQ_INT(vih->AvgTimePerFrame, 333333);
			CHECK(IsEqualGUID(after->subtype, MEDIASUBTYPE_NV12));
			FreeAmMediaType(after);
		}
		/* RGB24 is a DIB: its rows are 4-byte aligned, so custom widths must
		   be a multiple of 4 (NV12 and YUY2 accept any even width). */
		AM_MEDIA_TYPE rgbBad = MakeFormat(66, 36, 333333, MEDIASUBTYPE_RGB24);
		CHECK_EQ_INT(cfg->SetFormat(&rgbBad), VFW_E_TYPE_NOT_ACCEPTED);
		FreeAmMediaTypeFields(&rgbBad);
		AM_MEDIA_TYPE rgbGood = MakeFormat(68, 36, 333333, MEDIASUBTYPE_RGB24);
		CHECK_HR(cfg->SetFormat(&rgbGood));
		FreeAmMediaTypeFields(&rgbGood);
		AM_MEDIA_TYPE back = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
		CHECK_HR(cfg->SetFormat(&back));
		FreeAmMediaTypeFields(&back);
	}

	/* EnumMediaTypes lists the same 18 types. */
	IEnumMediaTypes* enumTypes = nullptr;
	CHECK_HR(pin->EnumMediaTypes(&enumTypes));
	if (enumTypes) {
		int n = 0;
		for (;;) {
			AM_MEDIA_TYPE* mt = nullptr;
			ULONG fetched = 0;
			HRESULT r = enumTypes->Next(1, &mt, &fetched);
			if (r != S_OK)
				break;
			CHECK(ValidVideoType(mt));
			FreeAmMediaType(mt);
			n++;
		}
		CHECK_EQ_INT(n, 18);
		enumTypes->Reset();
		CHECK_EQ_INT(enumTypes->Skip(0), S_OK);
		CHECK_EQ_INT(enumTypes->Skip(10), S_OK);
		CHECK_EQ_INT(enumTypes->Skip(8), S_OK);
		AM_MEDIA_TYPE* none = nullptr;
		ULONG fetched = 0;
		CHECK_EQ_INT(enumTypes->Next(1, &none, &fetched), S_FALSE);
		CHECK_EQ_INT(fetched, 0);
		enumTypes->Reset();
		CHECK_EQ_INT(enumTypes->Skip(0xFFFFFFFFu), S_FALSE);
		enumTypes->Reset();
		AM_MEDIA_TYPE* mt = nullptr;
		CHECK_HR(enumTypes->Next(1, &mt, &fetched));
		if (mt)
			FreeAmMediaType(mt);
		enumTypes->Release();
	}
	AM_MEDIA_TYPE accept = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(pin->QueryAccept(&accept));
	FreeAmMediaTypeFields(&accept);
	AM_MEDIA_TYPE reject = MakeFormat(64, 36, 333333, MEDIASUBTYPE_MPEG2_VIDEO);
	CHECK_EQ_INT(pin->QueryAccept(&reject), S_FALSE);
	FreeAmMediaTypeFields(&reject);

	/* IKsPropertySet pin category: what capture apps (ffmpeg dshow) look for. */
	IKsPropertySet* ks = nullptr;
	CHECK_HR(pin->QueryInterface(__uuidof(IKsPropertySet), (void**)&ks));
	if (ks) {
		GUID category;
		DWORD returned = 0;
		CHECK_HR(ks->Get(AMPROPSETID_Pin, AMPROPERTY_PIN_CATEGORY, nullptr, 0, &category,
		                  sizeof(category), &returned));
		CHECK_EQ_INT(returned, sizeof(GUID));
		CHECK(IsEqualGUID(category, PIN_CATEGORY_CAPTURE));
		DWORD support = 0;
		CHECK_HR(ks->QuerySupported(AMPROPSETID_Pin, AMPROPERTY_PIN_CATEGORY, &support));
		CHECK_EQ_INT(support & 1, 1);
		CHECK_EQ_INT(ks->Get(AMPROPSETID_Pin, AMPROPERTY_PIN_CATEGORY, nullptr, 0, nullptr, 0, &returned), S_OK);
		CHECK_EQ_INT(returned, sizeof(GUID));
		CHECK_EQ_INT(ks->Get(AMPROPSETID_Pin, AMPROPERTY_PIN_CATEGORY, nullptr, 0, &category, 2, &returned),
		             E_INVALIDARG);
		CHECK(FAILED(ks->Set(AMPROPSETID_Pin, AMPROPERTY_PIN_CATEGORY, nullptr, 0, &category, sizeof(category))));
		ks->Release();
	}

	/* Connect to the fake input pin: the preferred format is used. */
	FakeInputPin* fake = new FakeInputPin();
	hr = pin->Connect(fake, nullptr);
	CHECK_HR(hr);
	GUID negotiated;
	if (fake->MediaSubtype(&negotiated)) {
		CHECK(IsEqualGUID(negotiated, MEDIASUBTYPE_NV12));
	}
	CHECK(fake->ConnectedToPin(pin));
	CHECK(fake->AllocatorNotified());
	IPin* connectedTo = nullptr;
	CHECK_HR(pin->ConnectedTo(&connectedTo));
	CHECK(connectedTo == fake);
	if (connectedTo)
		connectedTo->Release();
	AM_MEDIA_TYPE connMt;
	ZeroMemory(&connMt, sizeof(connMt));
	CHECK_HR(pin->ConnectionMediaType(&connMt));
	if (connMt.pbFormat) {
		const VIDEOINFOHEADER* vih = (const VIDEOINFOHEADER*)connMt.pbFormat;
		CHECK_EQ_INT(vih->bmiHeader.biWidth, 64);
		CHECK_EQ_INT(vih->bmiHeader.biHeight, 36);
		CoTaskMemFree(connMt.pbFormat);
	}
	/* Setting a format while connected is refused. */
	AM_MEDIA_TYPE during = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_EQ_INT(cfg ? cfg->SetFormat(&during) : VFW_E_ALREADY_CONNECTED, VFW_E_ALREADY_CONNECTED);
	FreeAmMediaTypeFields(&during);
	/* IPin::QueryAccept: S_OK means the type is accepted now or after a pin
	   reconnection. A connected pin answers S_OK for every supported format
	   (the graph reconnects through Disconnect + Connect), which is what the
	   Smart Tee asks when it renegotiates the upstream type for a renderer. */
	AM_MEDIA_TYPE sameFmt = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(pin->QueryAccept(&sameFmt));
	FreeAmMediaTypeFields(&sameFmt);
	AM_MEDIA_TYPE otherFmt = MakeFormat(128, 72, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(pin->QueryAccept(&otherFmt));
	FreeAmMediaTypeFields(&otherFmt);
	AM_MEDIA_TYPE otherSub = MakeFormat(64, 36, 333333, MEDIASUBTYPE_YUY2);
	CHECK_HR(pin->QueryAccept(&otherSub));
	FreeAmMediaTypeFields(&otherSub);
	/* Formats the filter cannot produce are still rejected: odd dimensions,
	   an unsupported frame interval, and RGB24 widths whose DIB stride is not
	   4-byte aligned. */
	AM_MEDIA_TYPE oddDims = MakeFormat(65, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_EQ_INT(pin->QueryAccept(&oddDims), S_FALSE);
	FreeAmMediaTypeFields(&oddDims);
	AM_MEDIA_TYPE tooFast = MakeFormat(64, 36, 50000, MEDIASUBTYPE_NV12);
	CHECK_EQ_INT(pin->QueryAccept(&tooFast), S_FALSE);
	FreeAmMediaTypeFields(&tooFast);
	AM_MEDIA_TYPE rgbUnaligned = MakeFormat(66, 36, 333333, MEDIASUBTYPE_RGB24);
	CHECK_EQ_INT(pin->QueryAccept(&rgbUnaligned), S_FALSE);
	FreeAmMediaTypeFields(&rgbUnaligned);
	/* A second connection is refused. */
	FakeInputPin* second = new FakeInputPin();
	CHECK_EQ_INT(pin->Connect(second, nullptr), VFW_E_ALREADY_CONNECTED);
	second->Release();

	const int width = 64;
	const int height = 36;
	const int frameBytes = vircam_frame_bytes(width, height, VIRCAM_NV12);
	const REFERENCE_TIME dur = 333333;

	section.PublishSolid(255, 0, 0, 4, 4); /* red source picture */

	/* Pause: one preroll sample. */
	CHECK_HR(filter->Pause());
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 1; }, 2000));
	CHECK_EQ_INT(fake->SampleCount() >= 1, 1);
	if (fake->SampleCount() >= 1) {
		FakeInputPin::Sample s = fake->SampleAt(0);
		CHECK(s.preroll);
		CHECK(s.sync);
		CHECK(s.sample2Ok);
		CHECK_EQ_INT(s.length, frameBytes);
		CHECK_EQ_INT(s.start, 0);
		CHECK_EQ_INT(s.stop, dur);
	}
	/* Paused does not keep producing frames. */
	Sleep(120);
	CHECK_EQ_INT(fake->SampleCount(), 1);

	/* While attached, the virtual camera words are stamped and the OBS
	   plugin consumer words stay untouched. */
	struct mirrpane_header* hdr = section.Header();
	uint64_t vcamWord = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0);
	CHECK_EQ_INT((uint32_t)(vcamWord >> 32) & MIRRPANE_VCAM_ATTACHED, MIRRPANE_VCAM_ATTACHED);
	CHECK_EQ_INT((uint32_t)vcamWord, (uint32_t)GetCurrentProcessId());
	CHECK_EQ_INT(hdr->consumer_flags, 0);
	uint64_t hb1 = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[2], 0, 0);
	CHECK(hb1 != 0);
	/* The filter stamped its negotiated output into the request word
	   (Reserved1[3]): 64x36 NV12. */
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0),
	             (LONG64)mirrpane_vcam_request_word(64, 36, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId()));

	/* Run: paced frames with advancing timestamps. */
	const REFERENCE_TIME runStart = 10000000; /* 1 second */
	CHECK_HR(filter->Run(runStart));
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 6; }, 2000));
	size_t runCount = 0;
	size_t base = fake->FirstRunningFrom(runStart, 0, &runCount);
	CHECK(base + 2 < runCount);
	if (base + 2 < runCount) {
		FakeInputPin::Sample s0 = fake->SampleAt(base);
		FakeInputPin::Sample s1 = fake->SampleAt(base + 1);
		FakeInputPin::Sample s2 = fake->SampleAt(base + 2);
		CHECK(!s0.preroll);
		CHECK(s0.start >= runStart);
		CHECK(s0.sync);
		CHECK(s0.sample2Ok);
		CHECK_EQ_INT(s0.stop - s0.start, dur);
		/* Falling more than four frames behind makes the worker skip ahead,
		   so consecutive starts are positive multiples of the interval. */
		CHECK(s1.start > s0.start && (s1.start - s0.start) % dur == 0);
		CHECK(s2.start > s1.start && (s2.start - s1.start) % dur == 0);
		CHECK_EQ_INT(s1.stop, s1.start + dur);
		CHECK_EQ_INT(s0.length, frameBytes);
		/* Red 4x4 scaled into a 64x36 frame: fit rect 36x36 at x=14.
		   NV12 top-down: Y plane then UV plane. */
		const uint8_t* yplane = s0.data.data();
		const uint8_t* uvplane = s0.data.data() + width * height;
		CHECK_EQ_INT(yplane[18 * width + 32], 63); /* red centre */
		CHECK_EQ_INT(yplane[18 * width + 5], 16);  /* black letterbox */
		CHECK_EQ_INT(yplane[18 * width + 60], 16);
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32], 102);     /* U */
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32 + 1], 240); /* V */
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 4], 128);      /* black U */
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 5], 128);      /* black V */
		CHECK_EQ_INT(uvplane[(0 / 2) * width + 4], 128);       /* left letterbox */
	}
	/* Heartbeat advances and the picture is adopted. */
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 7; }, 2000));
	uint64_t hb2 = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[2], 0, 0);
	CHECK(hb2 != hb1);
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&hdr->consumer_adopted, 0, 0) > 0);

	/* A new published picture reaches the camera (blue source). */
	section.PublishSolid(0, 0, 255, 4, 4);
	bool sawBlue = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (s.start >= runStart && (size_t)s.length == (size_t)frameBytes &&
				    s.data[18 * width + 32] == 32)
					return true;
			}
			return false;
		},
		2000);
	CHECK(sawBlue);
	if (sawBlue) {
		size_t n = fake->SampleCount();
		FakeInputPin::Sample blue = fake->SampleAt(n - 1);
		const uint8_t* uvplane = blue.data.data() + width * height;
		CHECK_EQ_INT(blue.data[18 * width + 32], 32);
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32], 240);
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32 + 1], 118);
	}

	/* Another camera instance replaced the attach word (or a detach cleared
	   it); the next heartbeat stamps this instance back. */
	InterlockedExchange64((volatile LONG64*)&hdr->reserved1[1],
	                      (LONG64)(((uint64_t)MIRRPANE_VCAM_ATTACHED << 32) | 424242u));
	CHECK(WaitUntil(
		[&] {
			return (uint32_t)InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0) ==
			       (uint32_t)GetCurrentProcessId();
		},
		2000));

	/* Resetting the published picture (mirroring stopped) shows black, not
	   the last picture. */
	section.ClearPublish();
	bool sawBlack = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (s.start >= runStart && (size_t)s.length == (size_t)frameBytes &&
				    s.data[18 * width + 32] == 16)
					return true;
			}
			return false;
		},
		2000);
	CHECK(sawBlack);
	if (sawBlack) {
		size_t n = fake->SampleCount();
		FakeInputPin::Sample black = fake->SampleAt(n - 1);
		const uint8_t* uvplane = black.data.data() + width * height;
		CHECK_EQ_INT(black.data[18 * width + 32], 16);
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32], 128);
		CHECK_EQ_INT(uvplane[(18 / 2) * width + 32 + 1], 128);
	}

	/* Stop: no more samples, the virtual camera words are cleared. */
	CHECK_HR(filter->Stop());
	size_t stoppedAt = fake->SampleCount();
	Sleep(100);
	CHECK_EQ_INT(fake->SampleCount(), stoppedAt);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
	/* Detach leaves a word another instance wrote in the meantime alone. */
	struct mirrpane_reader probe;
	memset(&probe, 0, sizeof(probe));
	probe.hdr = hdr;
	probe.pid = (uint32_t)GetCurrentProcessId();
	const uint64_t foreign = ((uint64_t)MIRRPANE_VCAM_ATTACHED << 32) | 424242u;
	InterlockedExchange64((volatile LONG64*)&hdr->reserved1[1], (LONG64)foreign);
	mirrpane_vcam_detach(&probe);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0), (LONG64)foreign);
	InterlockedExchange64((volatile LONG64*)&hdr->reserved1[1], 0);
	CHECK(fake->NewSegmentCalls() >= 1);
	CHECK(fake->BeginFlushCalls() >= 1);
	CHECK(fake->EndFlushCalls() >= 1);

	/* Resume: Run again delivers from the new start time. */
	const REFERENCE_TIME runStart2 = 5000000;
	size_t beforeResume = fake->SampleCount();
	CHECK_HR(filter->Run(runStart2));
	CHECK(WaitUntil([&] { return fake->SampleCount() >= beforeResume + 3; }, 2000));
	size_t resumeCount = 0;
	size_t resumeBase = fake->FirstRunningFrom(runStart2, beforeResume, &resumeCount);
	CHECK(resumeBase + 2 < resumeCount);
	if (resumeBase + 2 < resumeCount) {
		FakeInputPin::Sample s0 = fake->SampleAt(resumeBase);
		FakeInputPin::Sample s1 = fake->SampleAt(resumeBase + 1);
		CHECK(!s0.preroll);
		CHECK(s0.start >= runStart2);
		CHECK_EQ_INT(s0.stop - s0.start, dur);
		CHECK(s1.start > s0.start && (s1.start - s0.start) % dur == 0);
	}
	vcamWord = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0);
	CHECK_EQ_INT((uint32_t)(vcamWord >> 32) & MIRRPANE_VCAM_ATTACHED, MIRRPANE_VCAM_ATTACHED);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0),
	             (LONG64)mirrpane_vcam_request_word(64, 36, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId()));

	/* Disconnect stops the stream and releases the connection. */
	CHECK_HR(pin->Disconnect());
	CHECK(!fake->IsConnected());
	CHECK(fake->DisconnectCalls() >= 1);
	CHECK_EQ_INT(pin->ConnectedTo(&connectedTo), VFW_E_NOT_CONNECTED);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0), 0);

	CHECK(DllCanUnloadNow() == S_FALSE);
	if (cfg)
		cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();

	/* Everything released: the DLL can unload. */
	CHECK(DllCanUnloadNow() == S_OK);
}

/* Creates a filter and finds its output pin and IAMStreamConfig. */
static bool NewVircamFilter(IBaseFilter** filter, IPin** pin, IAMStreamConfig** cfg)
{
	*filter = nullptr;
	*pin = nullptr;
	*cfg = nullptr;
	IClassFactory* factory = nullptr;
	if (FAILED(DllGetClassObject(kVircamCLSID, __uuidof(IClassFactory), (void**)&factory)) || !factory)
		return false;
	HRESULT hr = factory->CreateInstance(nullptr, __uuidof(IBaseFilter), (void**)filter);
	factory->Release();
	if (FAILED(hr) || !*filter)
		return false;
	hr = (*filter)->FindPin(L"Output", pin);
	if (FAILED(hr) || !*pin) {
		(*filter)->Release();
		*filter = nullptr;
		return false;
	}
	hr = (*pin)->QueryInterface(__uuidof(IAMStreamConfig), (void**)cfg);
	if (FAILED(hr) || !*cfg) {
		(*pin)->Release();
		*pin = nullptr;
		(*filter)->Release();
		*filter = nullptr;
		return false;
	}
	return true;
}

/* The NV12 path end to end: the filter requests its negotiated output in
   Reserved1[3] and, when the producer publishes an NV12 picture of exactly
   that size, copies it (NV12), interleaves it (YUY2) or converts it back to
   RGB (RGB24) with no scaling. An NV12 picture of another size still renders
   through the RGBA scaler. */
static void TestNv12FastPath(FakeSection& section)
{
	struct mirrpane_header* hdr = section.Header();
	const int w = 64, h = 36;

	/* 1) NV12 64x36: the delivered sample is byte-identical to the slot. */
	{
		IBaseFilter* filter = nullptr;
		IPin* pin = nullptr;
		IAMStreamConfig* cfg = nullptr;
		if (!NewVircamFilter(&filter, &pin, &cfg)) {
			CHECK(false);
			return;
		}
		AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
		CHECK_HR(cfg->SetFormat(&fmt));
		FreeAmMediaTypeFields(&fmt);
		FakeInputPin* fake = new FakeInputPin();
		CHECK_HR(pin->Connect(fake, nullptr));
		CHECK_HR(filter->Run(10000000));
		CHECK(WaitUntil(
			[&] {
				return InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
				       (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId());
			},
			2000));
		std::vector<uint8_t> nv((size_t)w * h * 3 / 2);
		for (int i = 0; i < w * h; i++)
			nv[i] = (uint8_t)(16 + (i * 7) % 220);
		for (int i = 0; i < w * h / 2; i++)
			nv[w * h + i] = (uint8_t)((i & 1) ? 240 : 16);
		section.PublishNV12(nv.data(), w, h);
		const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);
		bool saw = WaitUntil(
			[&] {
				size_t n = fake->SampleCount();
				for (size_t i = n > 6 ? n - 6 : 0; i < n; i++) {
					FakeInputPin::Sample s = fake->SampleAt(i);
					if ((int)s.length == frameBytes && !s.preroll && s.data == nv)
						return true;
				}
				return false;
			},
			2000);
		CHECK(saw);
		CHECK_HR(filter->Stop());
		CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
		CHECK_HR(pin->Disconnect());
		cfg->Release();
		pin->Release();
		filter->Release();
		fake->Release();
		CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	}

	/* 2) YUY2 64x36: the filter requests YUY2 and interleaves the NV12 luma
	   and chroma itself. */
	{
		IBaseFilter* filter = nullptr;
		IPin* pin = nullptr;
		IAMStreamConfig* cfg = nullptr;
		if (!NewVircamFilter(&filter, &pin, &cfg)) {
			CHECK(false);
			return;
		}
		AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_YUY2);
		CHECK_HR(cfg->SetFormat(&fmt));
		FreeAmMediaTypeFields(&fmt);
		FakeInputPin* fake = new FakeInputPin();
		CHECK_HR(pin->Connect(fake, nullptr));
		CHECK_HR(filter->Run(10000000));
		CHECK(WaitUntil(
			[&] {
				return InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
				       (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_YUY2, GetCurrentProcessId());
			},
			2000));
		std::vector<uint8_t> nv((size_t)w * h * 3 / 2);
		for (int i = 0; i < w * h; i++)
			nv[i] = (uint8_t)(16 + (i * 5) % 220);
		for (int i = 0; i < w * h / 2; i++)
			nv[w * h + i] = (uint8_t)(16 + (i * 3) % 220);
		std::vector<uint8_t> want((size_t)w * h * 2);
		for (int y = 0; y < h; y++) {
			const uint8_t* yrow = &nv[y * w];
			const uint8_t* uvrow = &nv[w * h + (y / 2) * w];
			for (int x = 0; x < w; x += 2) {
				uint8_t* o = &want[(y * w + x) * 2];
				o[0] = yrow[x];
				o[1] = uvrow[x];
				o[2] = yrow[x + 1];
				o[3] = uvrow[x + 1];
			}
		}
		section.PublishNV12(nv.data(), w, h);
		bool saw = WaitUntil(
			[&] {
				size_t n = fake->SampleCount();
				for (size_t i = n > 6 ? n - 6 : 0; i < n; i++) {
					FakeInputPin::Sample s = fake->SampleAt(i);
					if (!s.preroll && s.data == want)
						return true;
				}
				return false;
			},
			2000);
		CHECK(saw);
		CHECK_HR(filter->Stop());
		CHECK_HR(pin->Disconnect());
		cfg->Release();
		pin->Release();
		filter->Release();
		fake->Release();
		CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	}

	/* 3) RGB24 68x36: solid red NV12 comes back as bottom-up B,G,R. */
	{
		const int rw = 68;
		IBaseFilter* filter = nullptr;
		IPin* pin = nullptr;
		IAMStreamConfig* cfg = nullptr;
		if (!NewVircamFilter(&filter, &pin, &cfg)) {
			CHECK(false);
			return;
		}
		AM_MEDIA_TYPE fmt = MakeFormat(rw, h, 333333, MEDIASUBTYPE_RGB24);
		CHECK_HR(cfg->SetFormat(&fmt));
		FreeAmMediaTypeFields(&fmt);
		FakeInputPin* fake = new FakeInputPin();
		CHECK_HR(pin->Connect(fake, nullptr));
		CHECK_HR(filter->Run(10000000));
		CHECK(WaitUntil(
			[&] {
				return InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
				       (LONG64)mirrpane_vcam_request_word(rw, h, MIRRPANE_VCAM_FORMAT_RGB24, GetCurrentProcessId());
			},
			2000));
		section.PublishNv12Solid(63, 102, 240, rw, h); /* BT.709 studio red */
		const int frameBytes = vircam_frame_bytes(rw, h, VIRCAM_RGB24);
		bool saw = WaitUntil(
			[&] {
				size_t n = fake->SampleCount();
				for (size_t i = n > 6 ? n - 6 : 0; i < n; i++) {
					FakeInputPin::Sample s = fake->SampleAt(i);
					if (s.preroll || (int)s.length != frameBytes)
						continue;
					bool red = true;
					for (int px = 0; px < rw * h; px++)
						red = red && s.data[px * 3 + 0] == 0 && s.data[px * 3 + 1] == 0 && s.data[px * 3 + 2] == 255;
					if (red)
						return true;
				}
				return false;
			},
			2000);
		CHECK(saw);
		CHECK_HR(filter->Stop());
		CHECK_HR(pin->Disconnect());
		cfg->Release();
		pin->Release();
		filter->Release();
		fake->Release();
		CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	}

	/* 4) An NV12 picture of another size than the negotiated output (another
	   camera instance's request won) still renders: 4x4 red into 64x36 fits
	   36x36 at x=14 with black bars. */
	{
		IBaseFilter* filter = nullptr;
		IPin* pin = nullptr;
		IAMStreamConfig* cfg = nullptr;
		if (!NewVircamFilter(&filter, &pin, &cfg)) {
			CHECK(false);
			return;
		}
		AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
		CHECK_HR(cfg->SetFormat(&fmt));
		FreeAmMediaTypeFields(&fmt);
		FakeInputPin* fake = new FakeInputPin();
		CHECK_HR(pin->Connect(fake, nullptr));
		CHECK_HR(filter->Run(10000000));
		CHECK(WaitUntil(
			[&] {
				return InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
				       (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId());
			},
			2000));
		section.PublishNv12Solid(63, 102, 240, 4, 4);
		const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);
		/* The single published picture is re-locked on every tick until a new
		   one arrives: three consecutive good samples prove the cached frame is
		   kept rather than replaced by black on a repeated sequence. */
		bool saw = WaitUntil(
			[&] {
				size_t n = fake->SampleCount();
				int run = 0;
				for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
					FakeInputPin::Sample s = fake->SampleAt(i);
					if (s.preroll || (int)s.length != frameBytes) {
						run = 0;
						continue;
					}
					const uint8_t* yp = s.data.data();
					const uint8_t* uvp = s.data.data() + w * h;
					bool ok = yp[18 * w + 32] >= 61 && yp[18 * w + 32] <= 65 && yp[18 * w + 5] == 16 &&
					          yp[18 * w + 60] == 16 && uvp[(18 / 2) * w + 32] >= 100 && uvp[(18 / 2) * w + 32] <= 104 &&
					          uvp[(18 / 2) * w + 33] >= 238 && uvp[(18 / 2) * w + 4] == 128 &&
					          uvp[(18 / 2) * w + 5] == 128;
					run = ok ? run + 1 : 0;
					if (run >= 3)
						return true;
				}
				return false;
			},
			2000);
		CHECK(saw);
		CHECK_HR(filter->Stop());
		CHECK_HR(pin->Disconnect());
		cfg->Release();
		pin->Release();
		filter->Release();
		fake->Release();
		CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	}
}

/* The dedicated virtual-camera section: when the receiver creates it the
   filter reads and stamps its words there (attach, heartbeat, request word)
   and renders the producer's pre-scaled NV12 picture unchanged; the OBS
   section and its legacy words are not used. */
static void TestDedicatedSection()
{
	FakeSection section;
	if (!section.Create(MIRRPANE_VCAM_SLOT_STRIDE)) {
		CHECK(false);
		return;
	}
	section.UseDedicated();
	struct mirrpane_header* hdr = section.Header();
	const int w = 64, h = 36;
	const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);

	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		section.Close();
		return;
	}
	AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&fmt));
	FreeAmMediaTypeFields(&fmt);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK_HR(filter->Run(10000000));
	CHECK(WaitUntil(
		[&] {
			return InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0) ==
			           (LONG64)(((uint64_t)MIRRPANE_VCAM_ATTACHED << 32) | (uint32_t)GetCurrentProcessId()) &&
			       InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
			           (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId());
		},
		2000));
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[2], 0, 0) != 0);
	/* The OBS plugin's own consumer words stay untouched. */
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&hdr->consumer_flags, 0, 0) == 0);

	std::vector<uint8_t> nv((size_t)w * h * 3 / 2);
	for (int y = 0; y < h; y++)
		for (int x = 0; x < w; x++)
			nv[(size_t)y * w + x] = (uint8_t)(y * 2 + x);
	for (size_t i = (size_t)w * h; i < nv.size(); i++)
		nv[i] = (uint8_t)(0x80 + (i & 7));
	section.PublishNV12(nv.data(), w, h);
	bool got = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 4 ? n - 4 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data == nv)
					return true;
			}
			return false;
		},
		2000);
	CHECK(got);

	CHECK_HR(filter->Stop());
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
	CHECK_HR(pin->Disconnect());
	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	section.Close();
}

/* A filter that started while only the OBS section existed (an older
   receiver) reads the legacy section. Once the receiver creates the dedicated
   section, the filter's upgrade probe switches over without restarting this
   process: the legacy words are cleared and the dedicated section carries the
   camera's words and pictures. */
static void TestUpgradeToDedicatedSection()
{
	FakeSection legacy;
	if (!legacy.Create()) {
		CHECK(false);
		return;
	}
	legacy.UseLegacy();
	struct mirrpane_header* lhdr = legacy.Header();
	const int w = 64, h = 36;
	const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);

	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		legacy.Close();
		return;
	}
	AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&fmt));
	FreeAmMediaTypeFields(&fmt);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK_HR(filter->Run(10000000));
	/* Legacy path: the words are stamped in the OBS section and an RGBA
	   picture published there is rendered. */
	CHECK(WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED &&
			       InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
			           (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId());
		},
		2000));
	legacy.PublishSolid(255, 0, 0, 4, 4); /* red source picture */
	bool sawRed = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 63)
					return true;
			}
			return false;
		},
		2000);
	CHECK(sawRed);

	/* The receiver now provides the dedicated section: the filter's probe (1 s
	   throttle) moves the camera over and clears the legacy words. */
	FakeSection dedicated;
	if (!dedicated.Create(MIRRPANE_VCAM_SLOT_STRIDE)) {
		CHECK(false);
		CHECK_HR(filter->Stop());
		cfg->Release();
		pin->Release();
		filter->Release();
		fake->Release();
		legacy.Close();
		return;
	}
	dedicated.SetDedicatedEnv();
	struct mirrpane_header* dhdr = dedicated.Header();
	bool moved = WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED &&
			       InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
			           (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId()) &&
			       InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0) == 0 &&
			       InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) == 0;
		},
		4000);
	CHECK(moved);
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&dhdr->consumer_flags, 0, 0) == 0);

	/* A picture published in the dedicated section reaches the camera; the
	   legacy section is no longer read. */
	dedicated.PublishSolid(0, 0, 255, 4, 4); /* blue source picture */
	bool sawBlue = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 32)
					return true;
			}
			return false;
		},
		2000);
	CHECK(sawBlue);

	CHECK_HR(filter->Stop());
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0), 0);
	CHECK_HR(pin->Disconnect());
	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	dedicated.Close();
	legacy.Close();
}

/* A pid no process uses, so the shm producer liveness check treats a section
   as left behind by a receiver that exited. */
static const uint32_t kDeadPid = 0x7FFFFFF0u;

/* Both sections present at startup: the dedicated section is preferred while
   its producer is alive, the OBS section's legacy words are never stamped and
   pictures published in the OBS section are not read. */
static void TestDedicatedPreferredOverLegacy()
{
	FakeSection legacy;
	FakeSection dedicated;
	if (!legacy.Create() || !dedicated.Create(MIRRPANE_VCAM_SLOT_STRIDE)) {
		CHECK(false);
		legacy.Close();
		dedicated.Close();
		return;
	}
	legacy.UseLegacy();
	dedicated.SetDedicatedEnv();
	struct mirrpane_header* lhdr = legacy.Header();
	struct mirrpane_header* dhdr = dedicated.Header();
	const int w = 64, h = 36;
	const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);

	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		legacy.Close();
		dedicated.Close();
		return;
	}
	AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&fmt));
	FreeAmMediaTypeFields(&fmt);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK_HR(filter->Run(10000000));
	CHECK(WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED &&
			       InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) ==
			           (LONG64)mirrpane_vcam_request_word(w, h, MIRRPANE_VCAM_FORMAT_NV12, GetCurrentProcessId());
		},
		2000));
	/* The live legacy section is ignored: its words stay zero. */
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[2], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);

	legacy.PublishSolid(255, 0, 0, 4, 4);     /* red: must not be read */
	dedicated.PublishSolid(0, 0, 255, 4, 4);  /* blue: must be read */
	bool sawBlue = WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 32)
					return true;
			}
			return false;
		},
		2000);
	CHECK(sawBlue);
	bool sawRed = false;
	for (size_t i = 0; i < fake->SampleCount(); i++) {
		FakeInputPin::Sample s = fake->SampleAt(i);
		if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 63)
			sawRed = true;
	}
	CHECK(!sawRed);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[2], 0, 0), 0);

	CHECK_HR(filter->Stop());
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0), 0);
	CHECK_HR(pin->Disconnect());
	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	legacy.Close();
	dedicated.Close();
}

/* Producer liveness drives the section choice in both directions: a dedicated
   section left by a receiver that exited does not shadow a live OBS section
   (an older receiver), and when the dedicated receiver exits the filter moves
   to a live OBS section; when a live receiver takes over the dedicated
   section again, the filter moves back. */
static void TestProducerLivenessFallback()
{
	FakeSection legacy;
	FakeSection dedicated;
	if (!legacy.Create() || !dedicated.Create(MIRRPANE_VCAM_SLOT_STRIDE)) {
		CHECK(false);
		legacy.Close();
		dedicated.Close();
		return;
	}
	legacy.UseLegacy();
	dedicated.SetProducerPID(kDeadPid);
	dedicated.SetDedicatedEnv();
	struct mirrpane_header* lhdr = legacy.Header();
	struct mirrpane_header* dhdr = dedicated.Header();
	const int w = 64, h = 36;
	const int frameBytes = vircam_frame_bytes(w, h, VIRCAM_NV12);

	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		legacy.Close();
		dedicated.Close();
		return;
	}
	AM_MEDIA_TYPE fmt = MakeFormat(w, h, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&fmt));
	FreeAmMediaTypeFields(&fmt);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK_HR(filter->Run(10000000));

	/* Startup: the dead dedicated section is skipped for the live OBS one. */
	CHECK(WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED;
		},
		2000));
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0), 0);
	legacy.PublishSolid(255, 0, 0, 4, 4); /* red */
	CHECK(WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 63)
					return true;
			}
			return false;
		},
		2000));

	/* A receiver adopts the dedicated section: the probe moves back to it. */
	dedicated.SetProducerPID(GetCurrentProcessId());
	bool moved = WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED &&
			       InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0) == 0 &&
			       InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) == 0;
		},
		4000);
	CHECK(moved);
	dedicated.PublishSolid(0, 0, 255, 4, 4); /* blue */
	CHECK(WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 32)
					return true;
			}
			return false;
		},
		2000));

	/* The dedicated receiver exits while the OBS producer is live: the filter
	   falls back to the OBS section instead of showing black. */
	dedicated.SetProducerPID(kDeadPid);
	bool fellBack = WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED &&
			       InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0) == 0 &&
			       InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) == 0;
		},
		4000);
	CHECK(fellBack);
	legacy.PublishSolid(0, 255, 0, 4, 4); /* green */
	CHECK(WaitUntil(
		[&] {
			size_t n = fake->SampleCount();
			for (size_t i = n > 8 ? n - 8 : 0; i < n; i++) {
				FakeInputPin::Sample s = fake->SampleAt(i);
				if (!s.preroll && (int)s.length == frameBytes && s.data[18 * w + 32] == 172)
					return true;
			}
			return false;
		},
		2000));

	CHECK_HR(filter->Stop());
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&lhdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&dhdr->reserved1[1], 0, 0), 0);
	CHECK_HR(pin->Disconnect());
	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	legacy.Close();
	dedicated.Close();
}

/* Two filter instances attached to the same section: the instance that stops
   first must not clear the attach or request word while the other instance
   is still reading, and the last one stopping clears both. The second
   instance runs at 1 fps so its worker cannot re-stamp a wrongly cleared word
   during the check. */
static void TestTwoInstancesShareAttachWord()
{
	FakeSection legacy;
	if (!legacy.Create()) {
		CHECK(false);
		return;
	}
	legacy.UseLegacy();
	struct mirrpane_header* hdr = legacy.Header();

	IBaseFilter* filterA = nullptr;
	IPin* pinA = nullptr;
	IAMStreamConfig* cfgA = nullptr;
	IBaseFilter* filterB = nullptr;
	IPin* pinB = nullptr;
	IAMStreamConfig* cfgB = nullptr;
	if (!NewVircamFilter(&filterA, &pinA, &cfgA) || !NewVircamFilter(&filterB, &pinB, &cfgB)) {
		CHECK(false);
		if (cfgA) cfgA->Release();
		if (pinA) pinA->Release();
		if (filterA) filterA->Release();
		if (cfgB) cfgB->Release();
		if (pinB) pinB->Release();
		if (filterB) filterB->Release();
		legacy.Close();
		return;
	}
	AM_MEDIA_TYPE fmtA = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfgA->SetFormat(&fmtA));
	FreeAmMediaTypeFields(&fmtA);
	AM_MEDIA_TYPE fmtB = MakeFormat(64, 36, 10000000, MEDIASUBTYPE_NV12);
	CHECK_HR(cfgB->SetFormat(&fmtB));
	FreeAmMediaTypeFields(&fmtB);

	FakeInputPin* fakeA = new FakeInputPin();
	FakeInputPin* fakeB = new FakeInputPin();
	CHECK_HR(pinA->Connect(fakeA, nullptr));
	CHECK_HR(filterA->Run(10000000));
	CHECK(WaitUntil(
		[&] {
			uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0);
			return (uint32_t)word == (uint32_t)GetCurrentProcessId() && (uint32_t)(word >> 32) == MIRRPANE_VCAM_ATTACHED;
		},
		2000));
	CHECK_HR(pinB->Connect(fakeB, nullptr));
	CHECK_HR(filterB->Run(20000000));
	CHECK(WaitUntil([&] { return fakeB->SampleCount() >= 1; }, 2000));

	/* A stops: B is still attached, so both words stay. */
	CHECK_HR(filterA->Stop());
	uint64_t word = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0);
	CHECK_EQ_INT((uint32_t)word, (uint32_t)GetCurrentProcessId());
	CHECK_EQ_INT((uint32_t)(word >> 32) & MIRRPANE_VCAM_ATTACHED, MIRRPANE_VCAM_ATTACHED);
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) != 0);
	Sleep(60);
	word = InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0);
	CHECK_EQ_INT((uint32_t)word, (uint32_t)GetCurrentProcessId());
	CHECK(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0) != 0);

	/* B stops: the last instance clears both words. */
	CHECK_HR(filterB->Stop());
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[1], 0, 0), 0);
	CHECK_EQ_INT(InterlockedCompareExchange64((volatile LONG64*)&hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0, 0), 0);

	CHECK_HR(pinA->Disconnect());
	CHECK_HR(pinB->Disconnect());
	cfgA->Release();
	pinA->Release();
	filterA->Release();
	fakeA->Release();
	cfgB->Release();
	pinB->Release();
	filterB->Release();
	fakeB->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
	legacy.Close();
}

/* JoinFilterGraph must not AddRef the graph: the graph owns its filters, so a
   filter-held reference forms a cycle that leaks both. QueryFilterInfo still
   hands the caller its own reference. */
static void TestFilterGraphLifetime()
{
	IClassFactory* factory = nullptr;
	CHECK_HR(DllGetClassObject(kVircamCLSID, __uuidof(IClassFactory), (void**)&factory));
	if (!factory)
		return;
	IBaseFilter* filter = nullptr;
	CHECK_HR(factory->CreateInstance(nullptr, __uuidof(IBaseFilter), (void**)&filter));
	factory->Release();
	if (!filter)
		return;

	FakeFilterGraph* g1 = new FakeFilterGraph();
	CHECK_EQ_INT(g1->RefCount(), 1);
	CHECK_HR(filter->JoinFilterGraph(g1, L"Vircam Test"));
	CHECK_EQ_INT(g1->RefCount(), 1);
	FILTER_INFO info;
	ZeroMemory(&info, sizeof(info));
	CHECK_HR(filter->QueryFilterInfo(&info));
	CHECK(info.pGraph == g1);
	CHECK_EQ_INT(g1->RefCount(), 2);
	CHECK(wcscmp(info.achName, L"Vircam Test") == 0);
	if (info.pGraph)
		info.pGraph->Release();
	CHECK_EQ_INT(g1->RefCount(), 1);
	/* The host drops the graph while the filter is still alive: without a
	   cycle the graph is destroyed at once. */
	g1->Release();
	CHECK_EQ_INT(InterlockedCompareExchange(&g_fakeGraphAlive, 0, 0), 0);

	FakeFilterGraph* g2 = new FakeFilterGraph();
	CHECK_HR(filter->JoinFilterGraph(g2, nullptr));
	ZeroMemory(&info, sizeof(info));
	CHECK_HR(filter->QueryFilterInfo(&info));
	CHECK(info.pGraph == g2);
	CHECK_EQ_INT(g2->RefCount(), 2);
	if (info.pGraph)
		info.pGraph->Release();
	CHECK(wcscmp(info.achName, L"鏡屏 MirrPane") == 0);
	CHECK_HR(filter->JoinFilterGraph(nullptr, nullptr));
	ZeroMemory(&info, sizeof(info));
	CHECK_HR(filter->QueryFilterInfo(&info));
	CHECK(info.pGraph == nullptr);
	CHECK(wcscmp(info.achName, L"鏡屏 MirrPane") == 0);
	CHECK_EQ_INT(g2->RefCount(), 1);
	g2->Release();
	CHECK_EQ_INT(InterlockedCompareExchange(&g_fakeGraphAlive, 0, 0), 0);

	filter->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

/* A downstream pin that supplies its own committed allocator and holds its
   only sample: the filter's worker finds the pool empty. Stop() must still
   return promptly (blocking in the peer's GetBuffer would wait for a Decommit
   that has no wake contract). */
static void TestForeignAllocator()
{
	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		return;
	}
	AM_MEDIA_TYPE pref = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&pref));
	FreeAmMediaTypeFields(&pref);

	const int frameBytes = vircam_frame_bytes(64, 36, VIRCAM_NV12);
	HoldAllocator* alloc = new HoldAllocator(1, frameBytes);
	FakeInputPin* fake = new FakeInputPin();
	fake->InjectAllocator(alloc);
	IMediaSample* held = nullptr;
	CHECK_HR(alloc->GetBuffer(&held, nullptr, nullptr, 0));
	CHECK(held != nullptr);

	CHECK_HR(pin->Connect(fake, nullptr));
	/* The peer's allocator is used, but it is still announced through
	   NotifyAllocator (CBaseOutputPin::DecideAllocator's contract). The Smart
	   Tee that CaptureGraphBuilder2 inserts (Discord's camera path) records the
	   allocator from NotifyAllocator and fails its output connection with
	   E_POINTER when the upstream pin never announced one. */
	CHECK(fake->AllocatorNotified());
	CHECK_HR(filter->Run(10000000));
	Sleep(80);
	CHECK_EQ_INT(fake->SampleCount(), 0); /* pool empty: nothing delivered */
	ULONGLONG t0 = GetTickCount64();
	CHECK_HR(filter->Stop());
	ULONGLONG dt = GetTickCount64() - t0;
	CHECK(dt < 2000);

	/* Once the peer frees its sample, frames flow through its allocator. */
	if (held)
		alloc->ReleaseBuffer(held);
	held = nullptr;
	CHECK_HR(filter->Run(20000000));
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 2; }, 2000));
	if (fake->SampleCount() >= 2) {
		FakeInputPin::Sample s = fake->SampleAt(fake->SampleCount() - 1);
		CHECK_EQ_INT(s.length, frameBytes);
		CHECK_EQ_INT(s.size, frameBytes);
		CHECK(s.mediaTypeNone);
		CHECK(!s.preroll);
	}
	CHECK_HR(filter->Stop());
	CHECK_HR(pin->Disconnect());

	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	alloc->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

/* Reconnecting with a larger format on the allocator the downstream kept
   (as a BaseClasses input pin does) must not hand out the old, smaller
   samples: a stale sample returned after the new Commit is dropped, and
   every delivered sample has the new size. Also checks the IMediaSample
   media-type contract on the filter's own samples. */
static void TestReconnectLargerFormat()
{
	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		return;
	}
	AM_MEDIA_TYPE pref = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&pref));
	FreeAmMediaTypeFields(&pref);

	FakeInputPin* fake = new FakeInputPin();
	fake->SetReturnNotified(true); /* the pin keeps and returns the filter's allocator */
	fake->SetHoldSamples(true);    /* the downstream still holds its samples */
	fake->SetProbeMediaType(true);
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK(fake->AllocatorNotified());
	CHECK_HR(filter->Run(10000000));
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 2; }, 2000));
	CHECK(fake->MediaTypeOk());
	CHECK_HR(filter->Stop()); /* both samples are held; Decommit wakes the blocked worker */
	CHECK_HR(pin->Disconnect());

	AM_MEDIA_TYPE big = MakeFormat(128, 72, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&big));
	FreeAmMediaTypeFields(&big);
	CHECK_HR(pin->Connect(fake, nullptr));
	const int bigBytes = vircam_frame_bytes(128, 72, VIRCAM_NV12);
	size_t before = fake->SampleCount();
	CHECK_HR(filter->Run(20000000));
	/* Return the two stale 64x36 samples while the allocator is committed for
	   128x72: they must be dropped, not reused. */
	fake->ReleaseHeld();
	fake->SetHoldSamples(false);
	CHECK(WaitUntil([&] { return fake->SampleCount() >= before + 2; }, 2000));
	bool allBig = fake->SampleCount() >= before + 2;
	for (size_t i = before; i < fake->SampleCount(); i++) {
		FakeInputPin::Sample s = fake->SampleAt(i);
		allBig = allBig && s.size == bigBytes && s.length == bigBytes && !s.preroll;
	}
	CHECK(allBig);
	CHECK_HR(filter->Stop());
	CHECK_HR(pin->Disconnect());

	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

/* Enumerator for the one-pin fake sink filter. */
class FakePinEnum : public IEnumPins {
public:
	explicit FakePinEnum(IPin* pin) : m_ref(1), m_pin(pin), m_index(0) { m_pin->AddRef(); }
	~FakePinEnum() { m_pin->Release(); }

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IEnumPins))) {
			*ppv = static_cast<IEnumPins*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override
	{
		LONG n = InterlockedDecrement(&m_ref);
		if (n == 0) {
			delete this;
			return 0;
		}
		return (ULONG)n;
	}
	HRESULT STDMETHODCALLTYPE Next(ULONG cPins, IPin** ppPins, ULONG* pcFetched) override
	{
		if (!ppPins || cPins == 0)
			return E_POINTER;
		ULONG fetched = 0;
		if (m_index == 0) {
			ppPins[0] = m_pin;
			m_pin->AddRef();
			m_index = 1;
			fetched = 1;
		}
		if (pcFetched)
			*pcFetched = fetched;
		return fetched == cPins ? S_OK : S_FALSE;
	}
	HRESULT STDMETHODCALLTYPE Skip(ULONG cPins) override
	{
		if (m_index + cPins > 1) {
			m_index = 1;
			return S_FALSE;
		}
		m_index += cPins;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Reset() override
	{
		m_index = 0;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Clone(IEnumPins** ppEnum) override
	{
		if (!ppEnum)
			return E_POINTER;
		FakePinEnum* e = new FakePinEnum(m_pin);
		e->m_index = m_index;
		*ppEnum = e;
		return S_OK;
	}

private:
	LONG m_ref;
	IPin* m_pin;
	ULONG m_index;
};

/* A real IBaseFilter wrapping FakeInputPin so the graph can hold the sink in
   its filter list: IMediaControl::Run walks the graph through each pin's
   owning filter (QueryPinInfo), and a pin that is not part of a registered
   filter crashes the filter graph manager. */
class FakeSinkFilter : public IBaseFilter {
public:
	static const CLSID& Clsid()
	{
		static const CLSID kClsid = {0x9f3d2c11, 0x7a54, 0x4b8e, {0x8a, 0x11, 0x5c, 0x2e, 0x77, 0x90, 0x3d, 0x42}};
		return kClsid;
	}

	FakeSinkFilter() : m_ref(1), m_pin(new FakeInputPin()), m_graph(nullptr), m_clock(nullptr), m_state(State_Stopped)
	{
		m_pin->SetOwnerFilter(this);
	}
	~FakeSinkFilter()
	{
		m_pin->SetOwnerFilter(nullptr);
		m_pin->Release();
		if (m_clock)
			m_clock->Release();
	}

	FakeInputPin* Pin() { return m_pin; }

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IBaseFilter)) ||
		    IsEqualIID(riid, __uuidof(IMediaFilter)) || IsEqualIID(riid, __uuidof(IPersist))) {
			*ppv = static_cast<IBaseFilter*>(this);
			AddRef();
			return S_OK;
		}
		*ppv = nullptr;
		return E_NOINTERFACE;
	}
	ULONG STDMETHODCALLTYPE AddRef() override { return (ULONG)InterlockedIncrement(&m_ref); }
	ULONG STDMETHODCALLTYPE Release() override
	{
		LONG n = InterlockedDecrement(&m_ref);
		if (n == 0) {
			delete this;
			return 0;
		}
		return (ULONG)n;
	}

	/* IPersist */
	HRESULT STDMETHODCALLTYPE GetClassID(CLSID* pClassID) override
	{
		if (!pClassID)
			return E_POINTER;
		*pClassID = Clsid();
		return S_OK;
	}
	/* IMediaFilter */
	HRESULT STDMETHODCALLTYPE Stop() override
	{
		m_state = State_Stopped;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Pause() override
	{
		m_state = State_Paused;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE Run(REFERENCE_TIME) override
	{
		m_state = State_Running;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetState(DWORD, FILTER_STATE* State) override
	{
		if (!State)
			return E_POINTER;
		*State = m_state;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE SetSyncSource(IReferenceClock* pClock) override
	{
		if (pClock)
			pClock->AddRef();
		if (m_clock)
			m_clock->Release();
		m_clock = pClock;
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE GetSyncSource(IReferenceClock** ppClock) override
	{
		if (!ppClock)
			return E_POINTER;
		*ppClock = m_clock;
		if (m_clock)
			m_clock->AddRef();
		return S_OK;
	}
	/* IBaseFilter */
	HRESULT STDMETHODCALLTYPE EnumPins(IEnumPins** ppEnum) override
	{
		if (!ppEnum)
			return E_POINTER;
		*ppEnum = new FakePinEnum(m_pin);
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE FindPin(LPCWSTR Id, IPin** ppPin) override
	{
		if (!ppPin)
			return E_POINTER;
		*ppPin = nullptr;
		if (Id && _wcsicmp(Id, L"Input") == 0) {
			*ppPin = m_pin;
			m_pin->AddRef();
			return S_OK;
		}
		return VFW_E_NOT_FOUND;
	}
	HRESULT STDMETHODCALLTYPE QueryFilterInfo(FILTER_INFO* pInfo) override
	{
		if (!pInfo)
			return E_POINTER;
		wcsncpy_s(pInfo->achName, MAX_FILTER_NAME, m_name.c_str(), _TRUNCATE);
		pInfo->pGraph = m_graph;
		if (m_graph)
			m_graph->AddRef();
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE JoinFilterGraph(IFilterGraph* pGraph, LPCWSTR pName) override
	{
		m_graph = pGraph;
		m_name = pName ? pName : L"";
		return S_OK;
	}
	HRESULT STDMETHODCALLTYPE QueryVendorInfo(LPWSTR*) override { return E_NOTIMPL; }

private:
	LONG m_ref;
	FakeInputPin* m_pin;
	IFilterGraph* m_graph;
	IReferenceClock* m_clock;
	std::wstring m_name;
	FILTER_STATE m_state;
};

/* CaptureGraphBuilder2 routes a capture pin through the Smart Tee filter
   before it reaches the renderer, which is the graph Discord builds for its
   camera (RenderStream(PIN_CATEGORY_CAPTURE, MEDIATYPE_Video, filter, NULL,
   SampleGrabber)). The Smart Tee records the allocator its upstream pin
   announces through IMemInputPin::NotifyAllocator, and its own output
   connection fails with E_POINTER when no allocator was announced. The filter
   must therefore notify the input pin even when it streams through the pin's
   own allocator, and the Smart Tee's Capture pin must then deliver the
   filter's frames downstream. */
static void TestSmartTeeCaptureGraph()
{
	static const CLSID kClsidSmartTee = {0xcc58e280, 0x8aa1, 0x11d1, {0xb3, 0xf1, 0x00, 0xaa, 0x00, 0x37, 0x61, 0xc5}};
	IGraphBuilder* graph = nullptr;
	ICaptureGraphBuilder2* builder = nullptr;
	IBaseFilter* tee = nullptr;
	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	FakeSinkFilter* sink = nullptr;
	HRESULT hr = CoCreateInstance(CLSID_FilterGraph, nullptr, CLSCTX_INPROC_SERVER, IID_PPV_ARGS(&graph));
	CHECK_HR(hr);
	CHECK(graph != nullptr);
	hr = CoCreateInstance(CLSID_CaptureGraphBuilder2, nullptr, CLSCTX_INPROC_SERVER, IID_PPV_ARGS(&builder));
	CHECK_HR(hr);
	CHECK(builder != nullptr);
	if (!graph || !builder) {
		if (builder)
			builder->Release();
		if (graph)
			graph->Release();
		return;
	}
	CHECK_HR(builder->SetFiltergraph(graph));
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		builder->Release();
		graph->Release();
		return;
	}
	AM_MEDIA_TYPE pref = MakeFormat(640, 480, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&pref));
	FreeAmMediaTypeFields(&pref);
	CHECK_HR(graph->AddFilter(filter, L"Capture Filter"));
	sink = new FakeSinkFilter();
	sink->Pin()->SetAcceptReadOnly(true); /* the Smart Tee shares its allocator read-only */
	CHECK_HR(graph->AddFilter(sink, L"Sink"));
	hr = CoCreateInstance(kClsidSmartTee, nullptr, CLSCTX_INPROC_SERVER, IID_PPV_ARGS(&tee));
	CHECK_HR(hr);
	CHECK(tee != nullptr);
	if (tee) {
		CHECK_HR(graph->AddFilter(tee, L"Smart Tee"));
		IPin* teeIn = nullptr;
		IPin* teeCapture = nullptr;
		IEnumPins* ep = nullptr;
		CHECK_HR(tee->EnumPins(&ep));
		IPin* p = nullptr;
		while (ep && ep->Next(1, &p, nullptr) == S_OK) {
			PIN_DIRECTION dir;
			p->QueryDirection(&dir);
			PIN_INFO info;
			ZeroMemory(&info, sizeof(info));
			p->QueryPinInfo(&info);
			if (info.pFilter)
				info.pFilter->Release();
			if (dir == PINDIR_INPUT && !teeIn) {
				teeIn = p;
			} else if (dir == PINDIR_OUTPUT && !teeCapture && _wcsicmp(info.achName, L"Capture") == 0) {
				teeCapture = p;
			} else {
				p->Release();
			}
		}
		if (ep)
			ep->Release();
		CHECK(teeIn != nullptr);
		CHECK(teeCapture != nullptr);
		if (teeIn && teeCapture) {
			CHECK_HR(pin->Connect(teeIn, nullptr));
			CHECK_HR(teeCapture->Connect(sink->Pin(), nullptr));
			CHECK(sink->Pin()->AllocatorNotified());
			IMediaControl* ctl = nullptr;
			CHECK_HR(graph->QueryInterface(IID_PPV_ARGS(&ctl)));
			if (ctl) {
				CHECK_HR(ctl->Run());
				CHECK(WaitUntil([&] { return sink->Pin()->SampleCount() >= 2; }, 2000));
				if (sink->Pin()->SampleCount() >= 1) {
					FakeInputPin::Sample s = sink->Pin()->SampleAt(sink->Pin()->SampleCount() - 1);
					CHECK_EQ_INT(s.length, 640 * 480 * 3 / 2);
				}
				CHECK_HR(ctl->Stop());
				ctl->Release();
			}
			teeCapture->Disconnect();
			pin->Disconnect();
		}
		if (teeIn)
			teeIn->Release();
		if (teeCapture)
			teeCapture->Release();
		tee->Release();
	}
	cfg->Release();
	pin->Release();
	filter->Release();
	builder->Release();
	graph->Release();
	sink->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

/* A downstream Receive failure stops the worker instead of spinning on a
   failing sink; Stop still joins it. */
static void TestReceiveFailure()
{
	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		return;
	}
	AM_MEDIA_TYPE pref = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&pref));
	FreeAmMediaTypeFields(&pref);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	CHECK_HR(filter->Run(10000000));
	CHECK(WaitUntil([&] { return fake->SampleCount() >= 2; }, 2000));
	fake->SetReceiveFail(true);
	CHECK(WaitUntil([&] { return fake->ReceiveFailCalls() >= 1; }, 2000));
	long failedAt = fake->ReceiveCalls();
	Sleep(200);
	CHECK_EQ_INT(fake->ReceiveCalls(), failedAt);
	CHECK_HR(filter->Stop());
	CHECK_HR(pin->Disconnect());

	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

static bool RegReadString(HKEY root, const wchar_t* subkey, const wchar_t* value, std::wstring* out)
{
	HKEY k = nullptr;
	if (RegOpenKeyExW(root, subkey, 0, KEY_QUERY_VALUE, &k) != ERROR_SUCCESS)
		return false;
	DWORD type = 0, bytes = 0;
	bool ok = false;
	if (RegQueryValueExW(k, value, nullptr, &type, nullptr, &bytes) == ERROR_SUCCESS && type == REG_SZ &&
	    bytes >= sizeof(wchar_t)) {
		std::wstring s(bytes / sizeof(wchar_t), L'\0');
		if (RegQueryValueExW(k, value, nullptr, &type, (BYTE*)&s[0], &bytes) == ERROR_SUCCESS) {
			while (!s.empty() && s.back() == L'\0')
				s.pop_back();
			*out = s;
			ok = true;
		}
	}
	RegCloseKey(k);
	return ok;
}

static bool RegKeyExists(HKEY root, const wchar_t* subkey)
{
	HKEY k = nullptr;
	if (RegOpenKeyExW(root, subkey, 0, KEY_QUERY_VALUE, &k) != ERROR_SUCCESS)
		return false;
	RegCloseKey(k);
	return true;
}

/* DllRegisterServer / DllUnregisterServer against a scratch per-user root
   (MIRRPANE_VIRCAM_CLASSES_ROOT): the keys and values must match what the
   app's Go registration writes, and unregistering must remove them. */
static void TestDllRegistration()
{
	const wchar_t* kClsid = L"{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}";
	const wchar_t* kCategory = L"{860BB310-5D01-11d0-BD3B-00A0C911CE86}";
	wchar_t root[128];
	swprintf_s(root, L"Software\\MirrPaneVircamSelfTest-%lu", GetCurrentProcessId());
	wchar_t clsidKey[256], inprocKey[300], categoryKey[320], instanceKey[400];
	swprintf_s(clsidKey, L"%s\\CLSID\\%s", root, kClsid);
	swprintf_s(inprocKey, L"%s\\InprocServer32", clsidKey);
	swprintf_s(categoryKey, L"%s\\CLSID\\%s", root, kCategory);
	swprintf_s(instanceKey, L"%s\\Instance\\%s", categoryKey, kClsid);
	RegDeleteTreeW(HKEY_CURRENT_USER, clsidKey);
	RegDeleteTreeW(HKEY_CURRENT_USER, categoryKey);
	RegDeleteTreeW(HKEY_CURRENT_USER, root);

	SetEnvironmentVariableW(L"MIRRPANE_VIRCAM_CLASSES_ROOT", root);
	CHECK_EQ_INT(DllRegisterServer(), S_OK);

	std::wstring v;
	CHECK(RegReadString(HKEY_CURRENT_USER, clsidKey, nullptr, &v) && v == L"鏡屏 MirrPane");
	wchar_t module[MAX_PATH];
	DWORD n = GetModuleFileNameW(nullptr, module, MAX_PATH);
	std::wstring mod(module, n);
	CHECK(RegReadString(HKEY_CURRENT_USER, inprocKey, nullptr, &v) && v == mod);
	CHECK(RegReadString(HKEY_CURRENT_USER, inprocKey, L"ThreadingModel", &v) && v == L"Both");
	CHECK(RegReadString(HKEY_CURRENT_USER, instanceKey, L"CLSID", &v) && v == kClsid);
	CHECK(RegReadString(HKEY_CURRENT_USER, instanceKey, L"FriendlyName", &v) && v == L"鏡屏 MirrPane");
	HKEY k = nullptr;
	if (RegOpenKeyExW(HKEY_CURRENT_USER, instanceKey, 0, KEY_QUERY_VALUE, &k) == ERROR_SUCCESS) {
		BYTE data[128];
		DWORD type = 0, bytes = sizeof(data);
		CHECK(RegQueryValueExW(k, L"FilterData", nullptr, &type, data, &bytes) == ERROR_SUCCESS);
		CHECK_EQ_INT(type, REG_BINARY);
		CHECK_EQ_INT(bytes, 88);
		RegCloseKey(k);
	} else {
		CHECK(false);
	}

	CHECK_EQ_INT(DllUnregisterServer(), S_OK);
	CHECK(!RegKeyExists(HKEY_CURRENT_USER, clsidKey));
	CHECK(!RegKeyExists(HKEY_CURRENT_USER, instanceKey));

	RegDeleteTreeW(HKEY_CURRENT_USER, categoryKey);
	RegDeleteTreeW(HKEY_CURRENT_USER, root);
	SetEnvironmentVariableW(L"MIRRPANE_VIRCAM_CLASSES_ROOT", nullptr);
	CHECK(!RegKeyExists(HKEY_CURRENT_USER, root));
}

static void TestPinLifetimeSamplePropsAndAllocator()
{
	/* Pin lifetime must keep the owning filter alive after filter->Release(). */
	IBaseFilter* filter = nullptr;
	IPin* pin = nullptr;
	IAMStreamConfig* cfg = nullptr;
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		return;
	}
	filter->Release();
	filter = nullptr;
	CHECK_EQ_INT(DllCanUnloadNow(), S_FALSE);
	PIN_INFO pinfo;
	ZeroMemory(&pinfo, sizeof(pinfo));
	CHECK_HR(pin->QueryPinInfo(&pinfo));
	CHECK(pinfo.pFilter != nullptr);
	if (pinfo.pFilter)
		pinfo.pFilter->Release();
	/* Stream caps report bits per second (frame bytes * 8 * fps), not per frame. */
	AM_MEDIA_TYPE* mt = nullptr;
	VIDEO_STREAM_CONFIG_CAPS caps;
	ZeroMemory(&caps, sizeof(caps));
	CHECK_HR(cfg->GetStreamCaps(0, &mt, (BYTE*)&caps));
	if (mt) {
		int64_t expected = (int64_t)vircam_frame_bytes(1920, 1080, VIRCAM_NV12) * 8 * 10000000LL / 333333;
		CHECK_EQ_INT(caps.MinBitsPerSecond, expected);
		CHECK_EQ_INT(caps.MaxBitsPerSecond, expected);
		FreeAmMediaType(mt);
	}
	cfg->Release();
	pin->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);

	/* Allocator alignment, AM_GBF_* flags, and Sample::SetProperties
	   immutability/bounds obtained via the filter's notified IMemAllocator. */
	if (!NewVircamFilter(&filter, &pin, &cfg)) {
		CHECK(false);
		return;
	}
	AM_MEDIA_TYPE pref = MakeFormat(64, 36, 333333, MEDIASUBTYPE_NV12);
	CHECK_HR(cfg->SetFormat(&pref));
	FreeAmMediaTypeFields(&pref);
	FakeInputPin* fake = new FakeInputPin();
	CHECK_HR(pin->Connect(fake, nullptr));
	IMemAllocator* alloc = fake->CopyNotifiedAllocator();
	CHECK_HR(pin->Disconnect());
	CHECK(alloc != nullptr);
	if (alloc) {
		ALLOCATOR_PROPERTIES req, actual;
		ZeroMemory(&req, sizeof(req));
		ZeroMemory(&actual, sizeof(actual));
		req.cBuffers = 1;
		req.cbBuffer = 4096;
		req.cbAlign = 64;
		CHECK_HR(alloc->SetProperties(&req, &actual));
		CHECK_EQ_INT(actual.cbAlign, 64);
		CHECK_HR(alloc->Commit());

		IMediaSample* s = nullptr;
		CHECK_HR(alloc->GetBuffer(&s, nullptr, nullptr, AM_GBF_PREVFRAMESKIPPED | AM_GBF_NODDSURFACELOCK));
		CHECK(s != nullptr);
		if (s) {
			BYTE* ptr = nullptr;
			CHECK_HR(s->GetPointer(&ptr));
			CHECK(ptr != nullptr && (((uintptr_t)ptr) & 63u) == 0);
			IMediaSample2* s2 = nullptr;
			CHECK_HR(s->QueryInterface(__uuidof(IMediaSample2), (void**)&s2));
			if (s2) {
				AM_SAMPLE2_PROPERTIES props;
				ZeroMemory(&props, sizeof(props));
				CHECK_HR(s2->GetProperties(sizeof(props), (BYTE*)&props));
				BYTE* origBuf = props.pbBuffer;
				LONG origSize = props.cbBuffer;
				props.pbBuffer = nullptr;
				props.cbBuffer = 999999;
				props.lActual = 128;
				CHECK_HR(s2->SetProperties(sizeof(props), (const BYTE*)&props));
				AM_SAMPLE2_PROPERTIES after;
				ZeroMemory(&after, sizeof(after));
				CHECK_HR(s2->GetProperties(sizeof(after), (BYTE*)&after));
				CHECK(after.pbBuffer == origBuf);
				CHECK_EQ_INT(after.cbBuffer, origSize);
				CHECK_EQ_INT(after.lActual, 128);
				after.lActual = origSize + 1;
				CHECK_EQ_INT(s2->SetProperties(sizeof(after), (const BYTE*)&after), E_INVALIDARG);
				s2->Release();
			}
			s->Release();
		}
		CHECK_HR(alloc->Decommit());
		alloc->Release();
	}
	cfg->Release();
	pin->Release();
	filter->Release();
	fake->Release();
	CHECK_EQ_INT(DllCanUnloadNow(), S_OK);
}

int main()
{
	TestFormatMath();
	TestDllRegistration();
	TestFilterGraphLifetime();
	TestPinLifetimeSamplePropsAndAllocator();

	HRESULT co = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
	FakeSection section;
	if (!section.Create()) {
		printf("FAIL cannot create fake shared section\n");
		g_failures++;
	} else {
		section.UseLegacy();
		TestComFilter(section);
		TestForeignAllocator();
		TestReconnectLargerFormat();
		TestSmartTeeCaptureGraph();
		TestReceiveFailure();
		section.Close();
	}
	{
		FakeSection nvSection;
		if (!nvSection.Create()) {
			printf("FAIL cannot create fake shared section for the NV12 test\n");
			g_failures++;
		} else {
			nvSection.UseLegacy();
			TestNv12FastPath(nvSection);
			nvSection.Close();
		}
	}
	TestDedicatedSection();
	TestUpgradeToDedicatedSection();
	TestDedicatedPreferredOverLegacy();
	TestProducerLivenessFallback();
	TestTwoInstancesShareAttachWord();
	if (SUCCEEDED(co))
		CoUninitialize();

	if (g_failures > 0) {
		printf("test_vircam: %d failure(s)\n", g_failures);
		return 1;
	}
	printf("test_vircam: all checks passed\n");
	return 0;
}
