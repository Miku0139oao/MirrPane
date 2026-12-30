#include "vircam_format.h"

#include <stdlib.h>
#include <string.h>

static const int kSizes[][2] = {
	{1920, 1080},
	{1280, 720},
	{640, 480},
};

int vircam_supported_size(int index, int *width, int *height)
{
	if (index < 0 || index >= (int)(sizeof(kSizes) / sizeof(kSizes[0])))
		return 0;
	if (width)
		*width = kSizes[index][0];
	if (height)
		*height = kSizes[index][1];
	return 1;
}

int vircam_frame_bytes(int width, int height, enum vircam_format format)
{
	if (width <= 0 || height <= 0)
		return 0;
	switch (format) {
	case VIRCAM_NV12:
		return width * height + (width / 2) * height;
	case VIRCAM_YUY2:
		return width * height * 2;
	case VIRCAM_RGB24:
		return width * height * 3;
	}
	return 0;
}

struct vircam_rect vircam_fit_rect(int src_w, int src_h, int dst_w, int dst_h)
{
	struct vircam_rect r = {0, 0, dst_w & ~1, dst_h & ~1};
	if (src_w <= 0 || src_h <= 0 || r.w < 2 || r.h < 2)
		return r;
	int box_w = r.w, box_h = r.h;
	int w, h;
	/* Compare box_w/src_w with box_h/src_h without floating point. */
	if ((int64_t)box_w * src_h <= (int64_t)box_h * src_w) {
		w = box_w;
		h = (int)(((int64_t)src_h * box_w * 2 + src_w) / (2LL * src_w));
	} else {
		h = box_h;
		w = (int)(((int64_t)src_w * box_h * 2 + src_h) / (2LL * src_h));
	}
	w &= ~1;
	h &= ~1;
	if (w < 2)
		w = 2;
	if (h < 2)
		h = 2;
	if (w > box_w)
		w = box_w;
	if (h > box_h)
		h = box_h;
	r.w = w;
	r.h = h;
	r.x = ((box_w - w) / 2) & ~1;
	r.y = ((box_h - h) / 2) & ~1;
	return r;
}

void vircam_fill_black(uint8_t *dst, int width, int height, enum vircam_format format)
{
	if (!dst)
		return;
	int bytes = vircam_frame_bytes(width, height, format);
	if (bytes <= 0)
		return;
	if (format == VIRCAM_RGB24) {
		memset(dst, 0, (size_t)bytes);
		return;
	}
	int luma = width * height;
	memset(dst, 16, (size_t)luma); /* video-range black */
	if (format == VIRCAM_NV12) {
		memset(dst + luma, 128, (size_t)(bytes - luma));
		return;
	}
	/* YUY2: Y0 U Y1 V pairs, neutral chroma. */
	for (int i = 0; i < width * height; i += 2) {
		uint8_t *p = dst + (size_t)i * 2;
		p[0] = 16;
		p[1] = 128;
		p[2] = 16;
		p[3] = 128;
	}
}

struct xmap {
	int x0, x1;
	uint32_t fx; /* 0..255 weight of x1 */
};

struct ymap {
	int y0, y1;
	uint32_t fy; /* 0..255 weight of y1 */
};

static int map_coord(int dst, int src_len, int dst_len, uint32_t *frac)
{
	/* Source coordinate of the centre of destination sample dst, in 16.16
	   fixed point: (dst + 0.5) * src_len / dst_len - 0.5. */
	int64_t v = ((int64_t)(2 * dst + 1) * src_len * 32768) / dst_len - 32768;
	int64_t max = (int64_t)(src_len - 1) << 16;
	if (v < 0)
		v = 0;
	if (v > max)
		v = max;
	*frac = (uint32_t)((v >> 8) & 0xFF);
	return (int)(v >> 16);
}

/* Horizontal bilinear resample of one source row into packed RGBA. */
static void resample_row(const uint8_t *src_row, int src_bgra, const struct xmap *xm, int w, uint8_t *out)
{
	for (int x = 0; x < w; x++) {
		const uint8_t *p0 = src_row + (size_t)xm[x].x0 * 4;
		const uint8_t *p1 = src_row + (size_t)xm[x].x1 * 4;
		uint32_t fx = xm[x].fx;
		uint32_t gx = 256 - fx;
		int r0, g0, b0, r1, g1, b1;
		if (src_bgra) {
			b0 = p0[0];
			g0 = p0[1];
			r0 = p0[2];
			b1 = p1[0];
			g1 = p1[1];
			r1 = p1[2];
		} else {
			r0 = p0[0];
			g0 = p0[1];
			b0 = p0[2];
			r1 = p1[0];
			g1 = p1[1];
			b1 = p1[2];
		}
		uint8_t *o = out + (size_t)x * 4;
		if (fx == 0) {
			o[0] = (uint8_t)r0;
			o[1] = (uint8_t)g0;
			o[2] = (uint8_t)b0;
		} else {
			o[0] = (uint8_t)((r0 * gx + r1 * fx + 128) >> 8);
			o[1] = (uint8_t)((g0 * gx + g1 * fx + 128) >> 8);
			o[2] = (uint8_t)((b0 * gx + b1 * fx + 128) >> 8);
		}
		o[3] = 255;
	}
}

static inline int clamp_u8(int v)
{
	return v < 0 ? 0 : (v > 255 ? 255 : v);
}

/* BT.709, studio range (Y 16..235, U/V 16..240). */
static inline int rgb_y(int r, int g, int b)
{
	return clamp_u8(((47 * r + 157 * g + 16 * b + 128) >> 8) + 16);
}

static inline int rgb_u(int r, int g, int b)
{
	/* Weights sum to zero: neutral grey and white land exactly on U = 128. */
	return clamp_u8(((-26 * r - 86 * g + 112 * b + 128) >> 8) + 128);
}

static inline int rgb_v(int r, int g, int b)
{
	return clamp_u8(((112 * r - 102 * g - 10 * b + 128) >> 8) + 128);
}

/* Interpolates two RGBA rows vertically and writes one output row in the
 * destination format. y is the row inside the destination frame. For NV12,
 * uv_pending holds the chroma of the preceding even row until the odd row
 * completes the 2x2 chroma pair. */
static void blend_row(const uint8_t *ra, const uint8_t *rb, uint32_t fy, int fw, int fitx,
                      int dst_w, int dst_h, int y, enum vircam_format format, uint8_t *dst,
                      uint8_t *uv_pending)
{
	uint32_t wy = 256 - fy;
	int fx = fitx;
	switch (format) {
	case VIRCAM_RGB24: {
		/* DirectShow RGB24: bottom-up rows, B,G,R byte order. */
		uint8_t *row = dst + (size_t)(dst_h - 1 - y) * dst_w * 3 + (size_t)fx * 3;
		for (int x = 0; x < fw; x++) {
			const uint8_t *a = ra + (size_t)x * 4;
			const uint8_t *b = rb + (size_t)x * 4;
			int r = (a[0] * wy + b[0] * fy + 128) >> 8;
			int g = (a[1] * wy + b[1] * fy + 128) >> 8;
			int bl = (a[2] * wy + b[2] * fy + 128) >> 8;
			row[0] = (uint8_t)bl;
			row[1] = (uint8_t)g;
			row[2] = (uint8_t)r;
			row += 3;
		}
		break;
	}
	case VIRCAM_YUY2: {
		uint8_t *row = dst + (size_t)y * dst_w * 2 + (size_t)fx * 2;
		for (int x = 0; x < fw; x += 2) {
			const uint8_t *a0 = ra + (size_t)x * 4;
			const uint8_t *b0 = rb + (size_t)x * 4;
			const uint8_t *a1 = a0 + 4;
			const uint8_t *b1 = b0 + 4;
			int r0 = (a0[0] * wy + b0[0] * fy + 128) >> 8;
			int g0 = (a0[1] * wy + b0[1] * fy + 128) >> 8;
			int bl0 = (a0[2] * wy + b0[2] * fy + 128) >> 8;
			int r1 = (a1[0] * wy + b1[0] * fy + 128) >> 8;
			int g1 = (a1[1] * wy + b1[1] * fy + 128) >> 8;
			int bl1 = (a1[2] * wy + b1[2] * fy + 128) >> 8;
			int u = (rgb_u(r0, g0, bl0) + rgb_u(r1, g1, bl1) + 1) >> 1;
			int v = (rgb_v(r0, g0, bl0) + rgb_v(r1, g1, bl1) + 1) >> 1;
			row[0] = (uint8_t)rgb_y(r0, g0, bl0);
			row[1] = (uint8_t)u;
			row[2] = (uint8_t)rgb_y(r1, g1, bl1);
			row[3] = (uint8_t)v;
			row += 4;
		}
		break;
	}
	case VIRCAM_NV12:
	default: {
		uint8_t *yrow = dst + (size_t)y * dst_w + fx;
		uint8_t *uvrow = nullptr;
		uint8_t *uvpend = uv_pending ? uv_pending + fx : nullptr;
		if (y & 1) {
			uvrow = dst + (size_t)dst_w * dst_h + (size_t)(y >> 1) * dst_w + fx;
		}
		for (int x = 0; x < fw; x += 2) {
			const uint8_t *a0 = ra + (size_t)x * 4;
			const uint8_t *b0 = rb + (size_t)x * 4;
			const uint8_t *a1 = a0 + 4;
			const uint8_t *b1 = b0 + 4;
			int r0 = (a0[0] * wy + b0[0] * fy + 128) >> 8;
			int g0 = (a0[1] * wy + b0[1] * fy + 128) >> 8;
			int bl0 = (a0[2] * wy + b0[2] * fy + 128) >> 8;
			int r1 = (a1[0] * wy + b1[0] * fy + 128) >> 8;
			int g1 = (a1[1] * wy + b1[1] * fy + 128) >> 8;
			int bl1 = (a1[2] * wy + b1[2] * fy + 128) >> 8;
			yrow[0] = (uint8_t)rgb_y(r0, g0, bl0);
			yrow[1] = (uint8_t)rgb_y(r1, g1, bl1);
			int u = (rgb_u(r0, g0, bl0) + rgb_u(r1, g1, bl1) + 1) >> 1;
			int v = (rgb_v(r0, g0, bl0) + rgb_v(r1, g1, bl1) + 1) >> 1;
			if (uvrow) {
				/* Odd row completes the 2x2 chroma pair with the pending even row. */
				uvrow[0] = (uint8_t)((uvpend[0] + u + 1) >> 1);
				uvrow[1] = (uint8_t)((uvpend[1] + v + 1) >> 1);
				uvrow += 2;
				uvpend += 2;
			} else {
				uvpend[0] = (uint8_t)u;
				uvpend[1] = (uint8_t)v;
				uvpend += 2;
			}
			yrow += 2;
		}
		break;
	}
	}
}

void vircam_render(const uint8_t *src, int src_w, int src_h, int src_stride, int src_bgra,
                   uint8_t *dst, int dst_w, int dst_h, enum vircam_format format)
{
	int frame = vircam_frame_bytes(dst_w, dst_h, format);
	if (frame <= 0 || src_w <= 0 || src_h <= 0 || (int64_t)src_stride < (int64_t)src_w * 4 || !src || !dst)
		return;
	struct vircam_rect fit = vircam_fit_rect(src_w, src_h, dst_w, dst_h);
	int full = fit.x == 0 && fit.y == 0 && fit.w == dst_w && fit.h == dst_h;
	if (!full)
		vircam_fill_black(dst, dst_w, dst_h, format);

	struct xmap *xm = (struct xmap *)malloc(sizeof(*xm) * (size_t)fit.w);
	uint8_t *rowa = (uint8_t *)malloc((size_t)fit.w * 4);
	uint8_t *rowb = (uint8_t *)malloc((size_t)fit.w * 4);
	/* One row of chroma from the even row, waiting for its odd partner (NV12
	   only: dst_w bytes hold a full row of interleaved U/V pairs). */
	uint8_t *uv_pending = nullptr;
	if (format == VIRCAM_NV12)
		uv_pending = (uint8_t *)malloc((size_t)dst_w);
	if (!xm || !rowa || !rowb || (format == VIRCAM_NV12 && !uv_pending)) {
		free(xm);
		free(rowa);
		free(rowb);
		free(uv_pending);
		return;
	}
	for (int x = 0; x < fit.w; x++) {
		uint32_t f = 0;
		int x0 = map_coord(x, src_w, fit.w, &f);
		xm[x].x0 = x0;
		xm[x].x1 = x0 + 1 < src_w ? x0 + 1 : x0;
		xm[x].fx = xm[x].x1 == x0 ? 0 : f;
	}

	int row_a_src = -1, row_b_src = -1;
	for (int y = 0; y < fit.h; y++) {
		uint32_t fy = 0;
		int y0 = map_coord(y, src_h, fit.h, &fy);
		int y1 = y0 + 1 < src_h ? y0 + 1 : y0;
		if (y1 == y0)
			fy = 0;

		/* Keep the resampled row of y0 in rowb if rowb already holds it, so
		   consecutive destination rows share work. */
		if (row_a_src != y0) {
			if (row_b_src == y0) {
				uint8_t *t = rowa;
				rowa = rowb;
				rowb = t;
				int ti = row_a_src;
				row_a_src = row_b_src;
				row_b_src = ti;
			} else {
				resample_row(src + (size_t)y0 * src_stride, src_bgra, xm, fit.w, rowa);
				row_a_src = y0;
			}
		}
		const uint8_t *rb;
		if (fy == 0 || y1 == y0) {
			rb = rowa;
		} else {
			if (row_b_src != y1) {
				resample_row(src + (size_t)y1 * src_stride, src_bgra, xm, fit.w, rowb);
				row_b_src = y1;
			}
			rb = rowb;
		}
		blend_row(rowa, rb, fy, fit.w, fit.x, dst_w, dst_h, fit.y + y, format, dst, uv_pending);
	}

	free(uv_pending);
	free(rowa);
	free(rowb);
	free(xm);
}

/* Inverse of the RGB -> NV12 conversion above: BT.709 studio range back to
   8-bit RGB. The coefficients invert the forward integer matrix exactly
   (Y-16 = (47r+157g+16b)/256, U-128 = (-26r-86g+112b)/256,
   V-128 = (112r-102g-10b)/256), scaled by 256 and rounded. */
static inline void nv12_to_rgb(int y, int u, int v, int *r, int *g, int *b)
{
	int c = y - 16, d = u - 128, e = v - 128;
	*r = clamp_u8((298 * c - 2 * d + 460 * e + 128) >> 8);
	*g = clamp_u8((298 * c - 55 * d - 138 * e + 128) >> 8);
	*b = clamp_u8((298 * c + 543 * d + e + 128) >> 8);
}

void vircam_nv12_to_rgba(const uint8_t *src, int w, int h, uint8_t *dst)
{
	if (!src || !dst || w < 2 || h < 2 || (w & 1) || (h & 1))
		return;
	const uint8_t *uv = src + (size_t)w * h;
	for (int y = 0; y < h; y++) {
		const uint8_t *yrow = src + (size_t)y * w;
		const uint8_t *uvrow = uv + (size_t)(y >> 1) * w;
		uint8_t *out = dst + (size_t)y * w * 4;
		for (int x = 0; x < w; x += 2) {
			for (int k = 0; k < 2; k++) {
				int r, g, b;
				nv12_to_rgb(yrow[x + k], uvrow[x], uvrow[x + 1], &r, &g, &b);
				out[0] = (uint8_t)r;
				out[1] = (uint8_t)g;
				out[2] = (uint8_t)b;
				out[3] = 255;
				out += 4;
			}
		}
	}
}

void vircam_render_nv12(const uint8_t *src, int w, int h, uint8_t *dst, enum vircam_format format)
{
	if (!src || !dst || w < 2 || h < 2 || (w & 1) || (h & 1))
		return;
	int bytes = vircam_frame_bytes(w, h, format);
	if (bytes <= 0)
		return;
	const uint8_t *uv = src + (size_t)w * h;
	switch (format) {
	case VIRCAM_NV12:
		memcpy(dst, src, (size_t)bytes);
		return;
	case VIRCAM_YUY2: {
		for (int y = 0; y < h; y++) {
			const uint8_t *yrow = src + (size_t)y * w;
			const uint8_t *uvrow = uv + (size_t)(y >> 1) * w;
			uint8_t *out = dst + (size_t)y * w * 2;
			for (int x = 0; x < w; x += 2) {
				out[0] = yrow[x];
				out[1] = uvrow[x];
				out[2] = yrow[x + 1];
				out[3] = uvrow[x + 1];
				out += 4;
			}
		}
		return;
	}
	case VIRCAM_RGB24:
	default: {
		/* DirectShow RGB24: bottom-up rows, B,G,R byte order. */
		for (int y = 0; y < h; y++) {
			const uint8_t *yrow = src + (size_t)y * w;
			const uint8_t *uvrow = uv + (size_t)(y >> 1) * w;
			uint8_t *out = dst + (size_t)(h - 1 - y) * w * 3;
			for (int x = 0; x < w; x += 2) {
				for (int k = 0; k < 2; k++) {
					int r, g, b;
					nv12_to_rgb(yrow[x + k], uvrow[x], uvrow[x + 1], &r, &g, &b);
					out[0] = (uint8_t)b;
					out[1] = (uint8_t)g;
					out[2] = (uint8_t)r;
					out += 3;
				}
			}
		}
		return;
	}
	}
}
