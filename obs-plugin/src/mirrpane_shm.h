/*
 * Shared-memory reader for the MirrPane OBS plugin.
 *
 * MirrPane's receiver process publishes decoded pictures and PCM audio into a
 * fixed-name section. The layout and the claim/publish rules are defined by
 * backend/internal/obsfeed/obsfeed.go; this header mirrors them and pins every
 * offset with a static assertion, so a change on either side breaks the build
 * (or the C self-test) instead of reading the wrong bytes.
 *
 * The receiver also creates a dedicated section for the DirectShow virtual
 * camera (MIRRPANE_VCAM_SECTION). It uses the same header, slot and word
 * layout and the same magic and version, but each slot is sized for the
 * tightly packed NV12 picture of the full capacity instead of RGBA, and no
 * audio is written into it. The OBS plugin reads only the OBS section; the
 * virtual camera opens the dedicated section when a live receiver owns it and
 * falls back to the OBS section otherwise (an older receiver, or a section
 * left by one that exited).
 *
 * All timestamps are nanoseconds on the QueryPerformanceCounter clock, the
 * same clock OBS uses for os_gettime_ns().
 */
#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <windows.h>

#ifdef __cplusplus
extern "C" {
#endif

#define MIRRPANE_OBS_SECTION L"Local\\MirrPaneOBS"
#define MIRRPANE_OBS_EVENT L"Local\\MirrPaneOBS.frame"

/* Dedicated section the receiver creates for the DirectShow virtual camera:
   same header and slot protocol (same magic/version), slot_count 3 and the
   audio layout words, but every slot's byte budget is the tightly packed NV12
   picture of the full capacity (MIRRPANE_VCAM_SLOT_STRIDE) and the receiver
   never writes audio into it. The camera reads its requested NV12 picture
   (or, without a valid request, a source-size NV12 or RGBA picture) from
   here, so the OBS section stays free for the OBS plugin's GPU zero-copy
   path while a camera is attached. */
#define MIRRPANE_VCAM_SECTION L"Local\\MirrPaneVCam"
#define MIRRPANE_VCAM_SLOT_STRIDE                 \
	((uint64_t)MIRRPANE_SLOT_CAPACITY_WIDTH * \
	 (uint64_t)MIRRPANE_SLOT_CAPACITY_HEIGHT * 3u / 2u)

#define MIRRPANE_OBS_MAGIC 0x31304D4853424F4DULL /* "MOBSHM01" little endian */
#define MIRRPANE_OBS_VERSION 1u

#define MIRRPANE_HEADER_BYTES 0x1000u
#define MIRRPANE_SLOT_COUNT 3u
#define MIRRPANE_SLOT_ALIGN 0x10000u
#define MIRRPANE_AUDIO_OFFSET 0x1000u
#define MIRRPANE_AUDIO_RING_BYTES 0x40000u
#define MIRRPANE_SLOT_DATA_OFFSET 0x50000u
/* The slot capacity is a byte budget: 4096 x 2304 x 4 bytes. Any picture whose
   tightly packed RGBA rows fit (for example a 1080 x 2400 portrait phone) is
   accepted, matching the producer's own check. */
#define MIRRPANE_SLOT_CAPACITY_WIDTH 4096u
#define MIRRPANE_SLOT_CAPACITY_HEIGHT 2304u
#define MIRRPANE_SLOT_CAPACITY_BYTES (0x2400000ull)

#define MIRRPANE_FORMAT_RGBA 1u
#define MIRRPANE_FORMAT_DXGI_BGRA 2u /* DXGI shared B8G8R8A8_TYPELESS handle */
/* Tightly packed NV12: luma plane width*height bytes (row stride width)
   followed by the interleaved CbCr plane, width*height/2 bytes (row stride
   width). Width and height are even; slot->flags carries the colour
   (MIRRPANE_NV12_COLOR_BT709_STUDIO). On the OBS section the producer only
   publishes it while the virtual camera asks for it through the request word
   below (scaled and letterboxed to the requested output), so a reader that
   does not know the format never sees it there. On the dedicated
   virtual-camera section it carries either that requested picture or, while
   no valid request is stamped, the source-size picture (even dimensions that
   fit the slot), which the filter scales itself. */
#define MIRRPANE_FORMAT_NV12 3u
#define MIRRPANE_NV12_COLOR_BT709_STUDIO 1u

#define MIRRPANE_AUDIO_RATE 48000u
#define MIRRPANE_AUDIO_CHANNELS 2u
#define MIRRPANE_AUDIO_FORMAT_S16LE 1u
#define MIRRPANE_AUDIO_RECORD_MAGIC 0x52445541u /* "AUDR" little endian */
#define MIRRPANE_AUDIO_RECORD_HEADER 32u
#define MIRRPANE_AUDIO_RECORD_FLAG_SKIP 1u
#define MIRRPANE_AUDIO_MAX_FRAMES 4096u

#define MIRRPANE_CONSUMER_ATTACHED (1u << 0)
#define MIRRPANE_CONSUMER_WANT_GPU (1u << 1)

/*
 * The virtual camera filter keeps its own words in reserved1[1..3] so it never
 * shares ConsumerFlags with the OBS plugin: the plugin asks for GPU slots
 * there while the filter reads CPU pictures. In the dedicated virtual-camera
 * section the plugin's words (ConsumerPID, ConsumerFlags, ConsumerNS) stay
 * zero and reserved1[1..3] are the only consumer state; the reader's adopted
 * counters (ConsumerAdopted/Width/Height) are updated by
 * mirrpane_unlock_picture as on the OBS section. In the OBS section
 * reserved1[1..3] are the legacy path of an older filter, or of a filter that
 * started before a live receiver created the dedicated section.
 *
 * reserved1[1] = pid | flags << 32, reserved1[2] = heartbeat, and
 * reserved1[3] = request word: the output the filter negotiated so the
 * producer can pre-scale a picture for it, stamped with the low 16 bits of
 * the requesting process's pid so a request left behind by a crashed camera
 * is ignored once another process holds the attach word. A filter or producer
 * that does not know the request word leaves it zero: an older producer
 * publishes CPU RGBA at the source size, and a newer producer without a valid
 * request publishes source-size NV12 on the dedicated section when the even
 * decoded dimensions fit the slot and CPU RGBA at the source size otherwise
 * (and always CPU RGBA on the OBS section, which older plugins may read).
 */
#define MIRRPANE_VCAM_ATTACHED (1u << 0)

#define MIRRPANE_VCAM_REQUEST_WORD 3u
#define MIRRPANE_VCAM_REQUEST_VERSION 1u
#define MIRRPANE_VCAM_FORMAT_NV12 0u
#define MIRRPANE_VCAM_FORMAT_YUY2 1u
#define MIRRPANE_VCAM_FORMAT_RGB24 2u

/* bits 0..15 width, 16..31 height, 32..35 format, 40..47 request version,
   48..63 low 16 bits of the requesting process's pid (the producer ignores a
   request whose pid does not match the attach word in reserved1[1], so a stale
   request left by a crashed camera cannot steer a different camera's output) */
static __inline uint64_t mirrpane_vcam_request_word(uint32_t width, uint32_t height, uint32_t format, uint32_t pid)
{
	return (uint64_t)(width & 0xFFFFu) | ((uint64_t)(height & 0xFFFFu) << 16) |
	       ((uint64_t)(format & 0xFu) << 32) | ((uint64_t)MIRRPANE_VCAM_REQUEST_VERSION << 40) |
	       ((uint64_t)(pid & 0xFFFFu) << 48);
}

#define MIRRPANE_CLAIM_FREE 0u
#define MIRRPANE_CLAIM_WRITER 1u
#define MIRRPANE_CLAIM_READER 2u

struct mirrpane_slot {
	uint64_t seq;
	uint32_t claim;
	uint32_t flags;
	uint64_t frame_seq;
	uint32_t width;
	uint32_t height;
	uint32_t stride;
	uint32_t format;
	uint64_t write_ns;
	uint32_t writer_pid;
	uint32_t reader_pid; /* process holding the reader claim; stamped before the CAS, restored if it fails */
	uint64_t shared_handle;
};

struct mirrpane_header {
	uint64_t magic; /* 0x000 */
	uint32_t version; /* 0x008 */
	uint32_t header_bytes; /* 0x00C */
	uint32_t slot_count; /* 0x010 */
	uint32_t slot_align; /* 0x014 */
	uint64_t slot_data_offset; /* 0x018 */
	uint64_t slot_stride; /* 0x020 */
	uint64_t audio_offset; /* 0x028 */
	uint32_t audio_ring_bytes; /* 0x030 */
	uint32_t audio_rate; /* 0x034 */
	uint32_t audio_channels; /* 0x038 */
	uint32_t audio_format; /* 0x03C */
	uint32_t producer_pid; /* 0x040 */
	uint32_t flags; /* 0x044 */
	uint64_t generation; /* 0x048 */
	uint64_t publish; /* 0x050: seq << 2 | slot, 0 = no picture */
	uint64_t frame_seq; /* 0x058 */
	uint64_t last_publish_ns; /* 0x060 */
	uint64_t heartbeat_ns; /* 0x068 */
	uint32_t width; /* 0x070 */
	uint32_t height; /* 0x074 */
	uint32_t stride; /* 0x078 */
	uint32_t pixel_format; /* 0x07C */
	uint64_t adapter_luid; /* 0x080 */
	uint64_t dropped; /* 0x088 */
	uint64_t audio_write; /* 0x090: bytes committed since audio_epoch */
	uint32_t audio_epoch; /* 0x098 */
	uint32_t reserved0; /* 0x09C */
	uint32_t consumer_pid; /* 0x0A0 */
	uint32_t consumer_flags; /* 0x0A4 */
	uint64_t consumer_ns; /* 0x0A8: plugin heartbeat */
	uint64_t consumer_adopted; /* 0x0B0 */
	uint32_t consumer_width; /* 0x0B8 */
	uint32_t consumer_height; /* 0x0BC */
	uint64_t reserved1[8]; /* 0x0C0: [0] texture epoch, [1] vcam pid | flags << 32, [2] vcam heartbeat, [3] vcam request */
	struct mirrpane_slot slots[MIRRPANE_SLOT_COUNT]; /* 0x100 */
	uint8_t tail[MIRRPANE_HEADER_BYTES - 0x1C0];
};

struct mirrpane_audio_record {
	uint32_t magic;
	uint32_t flags;
	uint64_t timestamp_ns;
	uint32_t frames;
	uint32_t channels;
	uint32_t rate;
	uint32_t reserved;
};

#define MP_STATIC_ASSERT(cond, name) typedef char mp_assert_##name[(cond) ? 1 : -1]
#define MP_OFFSETOF(type, field) ((size_t)&(((type *)0)->field))

MP_STATIC_ASSERT(sizeof(struct mirrpane_slot) == 64, slot_size);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, claim) == 0x08, slot_claim);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, frame_seq) == 0x10, slot_frame_seq);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, width) == 0x18, slot_width);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, stride) == 0x20, slot_stride);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, format) == 0x24, slot_format);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, write_ns) == 0x28, slot_write_ns);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, writer_pid) == 0x30, slot_writer_pid);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, reader_pid) == 0x34, slot_reader_pid);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_slot, shared_handle) == 0x38, slot_handle);

MP_STATIC_ASSERT(sizeof(struct mirrpane_header) == MIRRPANE_HEADER_BYTES, header_size);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, magic) == 0x000, hdr_magic);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, version) == 0x008, hdr_version);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, header_bytes) == 0x00C, hdr_header_bytes);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, slot_count) == 0x010, hdr_slot_count);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, slot_align) == 0x014, hdr_slot_align);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, slot_data_offset) == 0x018, hdr_slot_data_offset);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, slot_stride) == 0x020, hdr_slot_stride);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_offset) == 0x028, hdr_audio_offset);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_ring_bytes) == 0x030, hdr_audio_ring_bytes);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_rate) == 0x034, hdr_audio_rate);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_channels) == 0x038, hdr_audio_channels);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_format) == 0x03C, hdr_audio_format);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, producer_pid) == 0x040, hdr_producer_pid);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, generation) == 0x048, hdr_generation);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, publish) == 0x050, hdr_publish);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, frame_seq) == 0x058, hdr_frame_seq);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, last_publish_ns) == 0x060, hdr_last_publish_ns);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, heartbeat_ns) == 0x068, hdr_heartbeat_ns);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, width) == 0x070, hdr_width);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, adapter_luid) == 0x080, hdr_adapter_luid);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, dropped) == 0x088, hdr_dropped);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_write) == 0x090, hdr_audio_write);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, audio_epoch) == 0x098, hdr_audio_epoch);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, consumer_pid) == 0x0A0, hdr_consumer_pid);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, consumer_flags) == 0x0A4, hdr_consumer_flags);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, consumer_ns) == 0x0A8, hdr_consumer_ns);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, consumer_adopted) == 0x0B0, hdr_consumer_adopted);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, consumer_width) == 0x0B8, hdr_consumer_width);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, reserved1) == 0x0C0, hdr_reserved1);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, reserved1) + 8 == 0x0C8, hdr_reserved1_1);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, reserved1) + 16 == 0x0D0, hdr_reserved1_2);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, reserved1) + 24 == 0x0D8, hdr_reserved1_3);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_header, slots) == 0x100, hdr_slots);
MP_STATIC_ASSERT(sizeof(struct mirrpane_audio_record) == MIRRPANE_AUDIO_RECORD_HEADER, record_size);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_audio_record, timestamp_ns) == 0x08, rec_ts);
MP_STATIC_ASSERT(MP_OFFSETOF(struct mirrpane_audio_record, frames) == 0x10, rec_frames);

/* Atomic word access: the producer is another process writing concurrently. */
static __inline uint32_t mirrpane_load32(const void *ptr)
{
	return (uint32_t)InterlockedCompareExchange((volatile LONG *)ptr, 0, 0);
}

static __inline uint64_t mirrpane_load64(const void *ptr)
{
	return (uint64_t)InterlockedCompareExchange64((volatile LONG64 *)ptr, 0, 0);
}

static __inline void mirrpane_store32(void *ptr, uint32_t value)
{
	InterlockedExchange((volatile LONG *)ptr, (LONG)value);
}

static __inline void mirrpane_store64(void *ptr, uint64_t value)
{
	InterlockedExchange64((volatile LONG64 *)ptr, (LONG64)value);
}

struct mirrpane_reader {
	HANDLE mapping;
	uint8_t *base;
	struct mirrpane_header *hdr;
	uint64_t slot_stride;
	uint32_t pid;

	/* Audio cursor; owned by the thread that reads audio. */
	uint32_t audio_epoch;
	uint64_t audio_read_total;
	uint64_t audio_read_pos;
	bool audio_started;
};

struct mirrpane_picture {
	uint8_t *pixels; /* CPU RGBA (height rows of stride bytes) or NV12 luma plane */
	uint8_t *uv; /* NV12 chroma plane (height/2 rows of width bytes); NULL otherwise */
	uint32_t width;
	uint32_t height;
	uint32_t stride;
	uint32_t format;
	uint32_t color; /* NV12 colour (MIRRPANE_NV12_COLOR_BT709_STUDIO); 0 otherwise */
	uint64_t seq;
	uint64_t shared_handle; /* DXGI shared HANDLE when format is DXGI_BGRA */
	uint32_t slot;
};

struct mirrpane_audio_chunk {
	uint64_t timestamp_ns;
	uint32_t frames;
	uint32_t channels;
	uint32_t rate;
	/* Copied out of the ring by mirrpane_read_audio, so the producer can
	   reuse the ring space without corrupting a chunk the caller still holds. */
	int16_t pcm[MIRRPANE_AUDIO_MAX_FRAMES * MIRRPANE_AUDIO_CHANNELS];
};

/* Opens the OBS section (NULL/zeroed reader on failure). */
bool mirrpane_open(struct mirrpane_reader *r);

/* Opens a section with an explicit name; the self-test uses unique names. Both
   the OBS section's RGBA slot stride and the dedicated virtual-camera
   section's NV12 slot stride are accepted; r->slot_stride carries the one the
   header declares and the picture checks use it as the slot's byte budget. */
bool mirrpane_open_named(struct mirrpane_reader *r, const wchar_t *name);

/* Closes the mapping. A zeroed reader is left zeroed. */
void mirrpane_close(struct mirrpane_reader *r);

/* Stamps ConsumerPID, ConsumerFlags and ConsumerNS (attach). */
void mirrpane_attach(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns);

/* Replaces ConsumerFlags without touching the heartbeat. */
void mirrpane_set_flags(struct mirrpane_reader *r, uint32_t flags);

/* The ConsumerFlags word currently in the header. */
uint32_t mirrpane_consumer_flags(const struct mirrpane_reader *r);

/* Stamps ConsumerNS: the producer publishes while this stays fresh. */
void mirrpane_heartbeat(struct mirrpane_reader *r, uint64_t now_ns);

/* Clears ConsumerFlags when this process is the recorded consumer. */
void mirrpane_detach(struct mirrpane_reader *r);

/* Stamps the virtual camera PID and flags, and its heartbeat (attach). */
void mirrpane_vcam_attach(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns);

/*
 * Refreshes the virtual camera heartbeat (the producer publishes while this
 * stays fresh), and re-stamps the PID/flags word when another camera instance
 * or a detach replaced it. Every instance stamps itself each frame, so one
 * camera stopping or overwriting the word never leaves the others detached.
 */
void mirrpane_vcam_heartbeat(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns);

/*
 * Stamps the virtual camera request word (Reserved1[3]): the output size and
 * format (MIRRPANE_VCAM_FORMAT_*) the filter negotiated. The producer builds
 * the picture at that size while the camera stays attached. Call it with the
 * attach and every heartbeat, like the attach word itself.
 */
void mirrpane_vcam_set_request(struct mirrpane_reader *r, uint32_t width, uint32_t height, uint32_t format);

/*
 * Clears the virtual camera word when it still holds this process's attach,
 * using a compare-and-swap on the exact word so a word another process wrote
 * in between is never cleared. Ownership is identified by PID: several camera
 * instances inside one process share the word, so the DirectShow filter
 * (and the Go reference consumer) keep a process-wide attachment count and
 * call this only when the last instance in the process stops. Clearing the
 * attach word also clears the request word.
 */
void mirrpane_vcam_detach(struct mirrpane_reader *r);

uint32_t mirrpane_producer_pid(const struct mirrpane_reader *r);
uint64_t mirrpane_generation(const struct mirrpane_reader *r);
uint64_t mirrpane_adapter_luid(const struct mirrpane_reader *r);

/* Whether a failed GPU shared-texture open should be retried. The header's
   adapter LUID is zero after a CPU commit, so only a non-zero LUID that differs
   from the one that failed (a decoder on another adapter) asks for a retry. */
bool mirrpane_gpu_retry_due(uint64_t adapter_luid, uint64_t failed_luid);

/* The current publish word: seq << 2 | slot, or 0 when no picture is shown. */
uint64_t mirrpane_publish(const struct mirrpane_reader *r);

/* The texture epoch word (Reserved1[0]). The producer bumps it whenever the
   decoder may release or replace the shared textures it published; a changed
   epoch means any cached shared-texture opens are stale. */
uint64_t mirrpane_texture_epoch(const struct mirrpane_reader *r);

/*
 * Claims the newest published slot as a reader. On success the slot stays
 * claimed until mirrpane_unlock_picture, so the producer cannot overwrite the
 * pixels or replace the shared texture meanwhile. The reader's PID is stamped
 * into the slot before the claim so the producer can take the slot back if
 * this process dies while holding it. Returns false when no picture is
 * published, the slot is busy, or the format or size is invalid: RGBA needs
 * stride == width*4 and stride*height within the slot; NV12 needs even
 * dimensions, stride == width, the BT.709 studio colour in slot->flags and
 * width*height*3/2 within the slot.
 */
bool mirrpane_lock_picture(struct mirrpane_reader *r, struct mirrpane_picture *out);

/*
 * Releases the claim. When adopted is true the picture is counted in
 * ConsumerAdopted and its size in ConsumerWidth/Height.
 */
void mirrpane_unlock_picture(struct mirrpane_reader *r, const struct mirrpane_picture *pic, bool adopted);

/*
 * Reads the PCM records committed since the last call (up to max chunks) into
 * the caller's chunk buffers and advances the cursor. When the producer is
 * within half a ring of lapping the reader (more than the ring holds minus that
 * margin waiting), the backlog is dropped and reading restarts at the next
 * committed record, so a stalled reader never reads a record the producer is
 * already overwriting. A new audio epoch restarts at the beginning of the ring.
 */
size_t mirrpane_read_audio(struct mirrpane_reader *r, struct mirrpane_audio_chunk *out, size_t max);

#ifdef __cplusplus
}
#endif
