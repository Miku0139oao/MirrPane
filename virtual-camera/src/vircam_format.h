/*
 * MirrPane Virtual Camera — picture conversion and scaling.
 *
 * Pure pixel math shared by the DirectShow source filter and its self-test:
 * RGBA/BGRA pictures from the receiver's shared memory are scaled (bilinear,
 * aspect-preserving, letterboxed) and converted into the uncompressed formats
 * the virtual camera exposes: NV12 (preferred), YUY2 and RGB24.
 *
 * Colour conversion uses BT.709 with studio (video) range, the matrix and
 * range HD cameras and the receiver's own NV12 pipeline use.
 */
#pragma once

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

enum vircam_format {
	VIRCAM_NV12 = 0,
	VIRCAM_YUY2 = 1,
	VIRCAM_RGB24 = 2,
};

/* Bytes one frame of the given format needs (width and height even). */
int vircam_frame_bytes(int width, int height, enum vircam_format format);

/* The frame sizes the virtual camera offers, largest first. */
int vircam_supported_size(int index, int *width, int *height);

struct vircam_rect {
	int x, y, w, h;
};

/* Aspect-preserving fit of a src_w x src_h picture into dst_w x dst_h,
 * centred, with even coordinates and extents so chroma planes stay aligned. */
struct vircam_rect vircam_fit_rect(int src_w, int src_h, int dst_w, int dst_h);

/* Writes a black frame: video-range Y=16/U=V=128 for the YUV formats, zero
 * for RGB24. */
void vircam_fill_black(uint8_t *dst, int width, int height, enum vircam_format format);

/*
 * Renders one frame: src is a src_w x src_h picture with src_stride bytes per
 * row in RGBA (src_bgra == false) or BGRA (src_bgra == true) byte order. dst
 * is a dst_w x dst_h frame in the requested format; the source is scaled
 * bilinearly into the centred fit rect and the rest is filled black.
 *
 * NV12 and YUY2 are written top-down, the order DirectShow video renderers
 * expect for these formats. RGB24 is written bottom-up (DirectShow's
 * positive-height RGB convention) in B,G,R byte order.
 *
 * dst_w and dst_h must be even and at least 2; the source must be non-empty.
 */
void vircam_render(const uint8_t *src, int src_w, int src_h, int src_stride, int src_bgra,
                   uint8_t *dst, int dst_w, int dst_h, enum vircam_format format);

/*
 * Renders one frame from a tightly packed NV12 source (the producer's
 * pre-scaled and letterboxed picture) of dst_w x dst_h pixels: src holds
 * dst_w*dst_h luma bytes followed by dst_w*dst_h/2 interleaved CbCr bytes, in
 * BT.709 studio range (Y 16..235, U/V 16..240), the same colour space the
 * receiver publishes. dst is a dst_w x dst_h frame in the requested format;
 * dimensions must be even and at least 2. No scaling happens here:
 *   - NV12: the source is copied unchanged.
 *   - YUY2: luma is interleaved with the 2x2-block chroma (Y0 U Y1 V).
 *   - RGB24: bottom-up B,G,R converted back from BT.709 studio range.
 */
void vircam_render_nv12(const uint8_t *src, int dst_w, int dst_h, uint8_t *dst, enum vircam_format format);

/*
 * Converts a tightly packed w x h NV12 picture (BT.709 studio range, even
 * dimensions) into opaque RGBA (row stride 4*w) in dst: the inverse of the
 * RGB -> NV12 conversion above. Used when an NV12 picture has to go through
 * the scaling RGBA renderer (for example a second camera instance that
 * negotiated a different size than the producer built).
 */
void vircam_nv12_to_rgba(const uint8_t *src, int w, int h, uint8_t *dst);

#ifdef __cplusplus
}
#endif
