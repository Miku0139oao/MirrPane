#include "mirrpane_shm.h"

#include <string.h>

/* Protocol identity exported as data symbols so the Go app can read it from
   the PE export table without loading the DLL (backend/internal/obsfeed/
   dllinfo.go). A component built for another protocol version is refused with
   a clear message at install/detect time instead of silently never matching
   the section header. Both DLLs compile this file, so both carry the symbols. */
__declspec(dllexport) const uint32_t MirrPaneShmProtocol = MIRRPANE_OBS_VERSION;
__declspec(dllexport) const uint64_t MirrPaneShmMagic = MIRRPANE_OBS_MAGIC;

/* Bytes a slot needs at the protocol's capacity (4096 x 2304 x 4), and the
   byte budget of one slot in the dedicated virtual-camera section (the tightly
   packed NV12 picture of the same capacity). */
#define MIRRPANE_SLOT_STRIDE_EXPECTED MIRRPANE_SLOT_CAPACITY_BYTES

MP_STATIC_ASSERT(MIRRPANE_VCAM_SLOT_STRIDE == 0xD80000ull, vcam_slot_stride);
MP_STATIC_ASSERT(MIRRPANE_VCAM_SLOT_STRIDE % MIRRPANE_SLOT_ALIGN == 0, vcam_slot_align);

/* A reader this close to being lapped (half a ring of unread audio) drops the
   backlog and restarts at the producer's write position. The margin keeps the
   producer at least half a ring away from the bytes the reader parses and
   copies, so a record can never be overwritten mid-copy. */
#define MIRRPANE_AUDIO_OVERRUN_MARGIN (MIRRPANE_AUDIO_RING_BYTES / 2u)

static bool header_compatible(const struct mirrpane_header *h)
{
	return h->magic == MIRRPANE_OBS_MAGIC && h->version == MIRRPANE_OBS_VERSION &&
	       h->header_bytes == MIRRPANE_HEADER_BYTES && h->slot_count == MIRRPANE_SLOT_COUNT &&
	       h->slot_align == MIRRPANE_SLOT_ALIGN && h->slot_data_offset == MIRRPANE_SLOT_DATA_OFFSET &&
	       (h->slot_stride == MIRRPANE_SLOT_STRIDE_EXPECTED || h->slot_stride == MIRRPANE_VCAM_SLOT_STRIDE) &&
	       h->audio_offset == MIRRPANE_AUDIO_OFFSET && h->audio_ring_bytes == MIRRPANE_AUDIO_RING_BYTES &&
	       h->audio_rate == MIRRPANE_AUDIO_RATE && h->audio_channels == MIRRPANE_AUDIO_CHANNELS &&
	       h->audio_format == MIRRPANE_AUDIO_FORMAT_S16LE;
}

bool mirrpane_open(struct mirrpane_reader *r)
{
	return mirrpane_open_named(r, MIRRPANE_OBS_SECTION);
}

bool mirrpane_open_named(struct mirrpane_reader *r, const wchar_t *name)
{
	if (!r)
		return false;
	memset(r, 0, sizeof(*r));
	if (!name)
		return false;

	HANDLE mapping = OpenFileMappingW(FILE_MAP_READ | FILE_MAP_WRITE, FALSE, name);
	if (!mapping)
		return false;
	uint8_t *base = (uint8_t *)MapViewOfFile(mapping, FILE_MAP_READ | FILE_MAP_WRITE, 0, 0, 0);
	if (!base) {
		CloseHandle(mapping);
		return false;
	}
	struct mirrpane_header *hdr = (struct mirrpane_header *)base;
	MEMORY_BASIC_INFORMATION mbi;
	if (VirtualQuery(base, &mbi, sizeof(mbi)) == 0 || mbi.RegionSize < MIRRPANE_HEADER_BYTES ||
	    !header_compatible(hdr)) {
		UnmapViewOfFile(base);
		CloseHandle(mapping);
		return false;
	}
	uint64_t slot_stride = hdr->slot_stride;
	if (slot_stride > (UINT64_MAX - MIRRPANE_SLOT_DATA_OFFSET) / MIRRPANE_SLOT_COUNT ||
	    (uint64_t)mbi.RegionSize < MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)MIRRPANE_SLOT_COUNT * slot_stride) {
		UnmapViewOfFile(base);
		CloseHandle(mapping);
		return false;
	}
	r->mapping = mapping;
	r->base = base;
	r->hdr = hdr;
	r->slot_stride = slot_stride;
	r->pid = (uint32_t)GetCurrentProcessId();
	return true;
}

void mirrpane_close(struct mirrpane_reader *r)
{
	if (!r)
		return;
	if (r->base)
		UnmapViewOfFile(r->base);
	if (r->mapping)
		CloseHandle(r->mapping);
	memset(r, 0, sizeof(*r));
}

void mirrpane_attach(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns)
{
	if (!r || !r->hdr)
		return;
	/* PID first: the producer records which process is attached. */
	mirrpane_store32(&r->hdr->consumer_pid, r->pid);
	mirrpane_store64(&r->hdr->consumer_ns, now_ns);
	mirrpane_store32(&r->hdr->consumer_flags, flags);
}

void mirrpane_set_flags(struct mirrpane_reader *r, uint32_t flags)
{
	if (!r || !r->hdr)
		return;
	mirrpane_store32(&r->hdr->consumer_flags, flags);
}

uint32_t mirrpane_consumer_flags(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load32(&r->hdr->consumer_flags) : 0;
}

void mirrpane_heartbeat(struct mirrpane_reader *r, uint64_t now_ns)
{
	if (!r || !r->hdr)
		return;
	mirrpane_store64(&r->hdr->consumer_ns, now_ns);
}

void mirrpane_detach(struct mirrpane_reader *r)
{
	if (!r || !r->hdr)
		return;
	if (mirrpane_load32(&r->hdr->consumer_pid) == r->pid)
		mirrpane_store32(&r->hdr->consumer_flags, 0);
}

void mirrpane_vcam_attach(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns)
{
	if (!r || !r->hdr)
		return;
	/* Heartbeat first: the attached bit is only ever seen with a fresh time. */
	mirrpane_store64(&r->hdr->reserved1[2], now_ns);
	mirrpane_store64(&r->hdr->reserved1[1], ((uint64_t)flags << 32) | (uint64_t)r->pid);
}

void mirrpane_vcam_heartbeat(struct mirrpane_reader *r, uint32_t flags, uint64_t now_ns)
{
	if (!r || !r->hdr)
		return;
	mirrpane_store64(&r->hdr->reserved1[2], now_ns);
	uint64_t want = ((uint64_t)flags << 32) | (uint64_t)r->pid;
	if (mirrpane_load64(&r->hdr->reserved1[1]) != want)
		mirrpane_store64(&r->hdr->reserved1[1], want);
}

void mirrpane_vcam_set_request(struct mirrpane_reader *r, uint32_t width, uint32_t height, uint32_t format)
{
	if (!r || !r->hdr)
		return;
	mirrpane_store64(&r->hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD],
	                 mirrpane_vcam_request_word(width, height, format, r->pid));
}

void mirrpane_vcam_detach(struct mirrpane_reader *r)
{
	if (!r || !r->hdr)
		return;
	/* Clear only the exact word observed, so a concurrent attach from
	   another instance is left for its own heartbeat to keep. The request
	   word is cleared with the attach word it belongs to. */
	for (;;) {
		uint64_t cur = mirrpane_load64(&r->hdr->reserved1[1]);
		if ((uint32_t)cur != r->pid)
			return;
		if ((uint64_t)InterlockedCompareExchange64((volatile LONG64 *)&r->hdr->reserved1[1], 0,
		                                           (LONG64)cur) == cur) {
			mirrpane_store64(&r->hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD], 0);
			return;
		}
	}
}

uint32_t mirrpane_producer_pid(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load32(&r->hdr->producer_pid) : 0;
}

uint64_t mirrpane_generation(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load64(&r->hdr->generation) : 0;
}

uint64_t mirrpane_adapter_luid(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load64(&r->hdr->adapter_luid) : 0;
}

bool mirrpane_gpu_retry_due(uint64_t adapter_luid, uint64_t failed_luid)
{
	return adapter_luid != 0 && adapter_luid != failed_luid;
}

uint64_t mirrpane_publish(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load64(&r->hdr->publish) : 0;
}

uint64_t mirrpane_texture_epoch(const struct mirrpane_reader *r)
{
	return (r && r->hdr) ? mirrpane_load64(&r->hdr->reserved1[0]) : 0;
}

bool mirrpane_lock_picture(struct mirrpane_reader *r, struct mirrpane_picture *out)
{
	if (!out)
		return false;
	memset(out, 0, sizeof(*out));
	if (!r || !r->hdr)
		return false;

	uint64_t publish = mirrpane_load64(&r->hdr->publish);
	if (publish == 0)
		return false;
	uint32_t index = (uint32_t)(publish & 3u);
	if (index >= MIRRPANE_SLOT_COUNT)
		return false;

	struct mirrpane_slot *slot = &r->hdr->slots[index];
	/* Stamp the owner before the claim: the producer reads reader_pid to tell
	   a live reader from one that died holding the slot. A failed attempt puts
	   the previous value back, so it never makes a dead claim look owned by
	   this live reader (which would block the producer from taking it back). */
	LONG prev = InterlockedExchange((volatile LONG *)&slot->reader_pid, (LONG)r->pid);
	if (InterlockedCompareExchange((volatile LONG *)&slot->claim, MIRRPANE_CLAIM_READER, MIRRPANE_CLAIM_FREE) !=
	    MIRRPANE_CLAIM_FREE) {
		InterlockedCompareExchange((volatile LONG *)&slot->reader_pid, prev, (LONG)r->pid);
		return false;
	}

	/* The producer fills the slot before publishing it, so between reading the
	   publish word and claiming the slot the slot may have been rewritten and
	   republished: its frame_seq then names a newer picture than the publish
	   word we read. Reject that stale publish and give the claim back; the
	   caller adopts the newer picture on its next call. */
	if (mirrpane_load64(&slot->frame_seq) != (publish >> 2)) {
		InterlockedExchange((volatile LONG *)&slot->claim, MIRRPANE_CLAIM_FREE);
		return false;
	}

	uint32_t width = slot->width;
	uint32_t height = slot->height;
	uint32_t stride = slot->stride;
	uint32_t format = slot->format;
	uint32_t flags = slot->flags;
	uint64_t handle = slot->shared_handle;

	/* The capacity is a byte budget, the same check the producer makes: any
	   aspect ratio whose tightly packed rows fit the slot is valid. The
	   checks are written so no 32-bit product can wrap. */
	bool ok = false;
	if (width > 0 && height > 0) {
		if (format == MIRRPANE_FORMAT_RGBA) {
			uint64_t row = (uint64_t)width * 4;
			if (stride == row && row <= r->slot_stride && (uint64_t)height <= r->slot_stride / row) {
				out->pixels = r->base + MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)index * r->slot_stride;
				ok = true;
			}
		} else if (format == MIRRPANE_FORMAT_DXGI_BGRA) {
			ok = handle != 0;
		} else if (format == MIRRPANE_FORMAT_NV12) {
			/* Tightly packed NV12: even dimensions, stride == width for both
			   planes, BT.709 studio colour, width*height*3/2 within the slot.
			   luma = w*h cannot wrap uint64 (both are 32-bit), and the split
			   comparison keeps luma + luma/2 from wrapping. */
			uint64_t luma = (uint64_t)width * (uint64_t)height;
			if (width >= 2 && height >= 2 && (width & 1u) == 0 && (height & 1u) == 0 && stride == width &&
			    flags == MIRRPANE_NV12_COLOR_BT709_STUDIO && luma <= r->slot_stride &&
			    luma / 2 <= r->slot_stride - luma) {
				uint8_t *data = r->base + MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)index * r->slot_stride;
				out->pixels = data;
				out->uv = data + luma;
				out->color = flags;
				ok = true;
			}
		}
	}
	if (!ok) {
		InterlockedExchange((volatile LONG *)&slot->claim, MIRRPANE_CLAIM_FREE);
		return false;
	}

	out->width = width;
	out->height = height;
	out->stride = stride;
	out->format = format;
	out->seq = publish >> 2;
	out->shared_handle = handle;
	out->slot = index;
	return true;
}

void mirrpane_unlock_picture(struct mirrpane_reader *r, const struct mirrpane_picture *pic, bool adopted)
{
	if (!r || !r->hdr || !pic || pic->slot >= MIRRPANE_SLOT_COUNT)
		return;
	if (adopted) {
		struct mirrpane_header *h = r->hdr;
		InterlockedIncrement64((volatile LONG64 *)&h->consumer_adopted);
		mirrpane_store32(&h->consumer_width, pic->width);
		mirrpane_store32(&h->consumer_height, pic->height);
	}
	InterlockedExchange((volatile LONG *)&r->hdr->slots[pic->slot].claim, MIRRPANE_CLAIM_FREE);
}

size_t mirrpane_read_audio(struct mirrpane_reader *r, struct mirrpane_audio_chunk *out, size_t max)
{
	if (!r || !r->hdr || !out || max == 0)
		return 0;
	struct mirrpane_header *h = r->hdr;

	uint32_t epoch = mirrpane_load32(&h->audio_epoch);
	if (!r->audio_started || epoch != r->audio_epoch) {
		r->audio_started = true;
		r->audio_epoch = epoch;
		r->audio_read_total = 0;
		r->audio_read_pos = 0;
	}

	const uint64_t ring_size = MIRRPANE_AUDIO_RING_BYTES;
	uint64_t write = mirrpane_load64(&h->audio_write);
	if (write < r->audio_read_total) {
		r->audio_read_total = 0;
		r->audio_read_pos = 0;
	}
	if (write - r->audio_read_total > ring_size - MIRRPANE_AUDIO_OVERRUN_MARGIN) {
		/* The producer is about to lap the reader: drop the backlog. */
		r->audio_read_total = write;
		r->audio_read_pos = write % ring_size;
		return 0;
	}

	uint8_t *ring = r->base + MIRRPANE_AUDIO_OFFSET;
	size_t count = 0;
	while (write - r->audio_read_total >= MIRRPANE_AUDIO_RECORD_HEADER) {
		if (r->audio_read_pos > ring_size || ring_size - r->audio_read_pos < MIRRPANE_AUDIO_RECORD_HEADER) {
			r->audio_read_total = write;
			r->audio_read_pos = write % ring_size;
			return count;
		}
		const struct mirrpane_audio_record *rec =
			(const struct mirrpane_audio_record *)(ring + r->audio_read_pos);
		if (rec->magic != MIRRPANE_AUDIO_RECORD_MAGIC) {
			r->audio_read_total = write;
			r->audio_read_pos = write % ring_size;
			return count;
		}
		if (rec->flags & MIRRPANE_AUDIO_RECORD_FLAG_SKIP) {
			uint64_t pad = ring_size - r->audio_read_pos;
			if (pad > write - r->audio_read_total) {
				r->audio_read_total = write;
				r->audio_read_pos = write % ring_size;
				return count;
			}
			r->audio_read_total += pad;
			r->audio_read_pos = 0;
			continue;
		}
		uint64_t frames = rec->frames;
		if (frames == 0 || frames > MIRRPANE_AUDIO_MAX_FRAMES || rec->channels != MIRRPANE_AUDIO_CHANNELS ||
		    rec->rate != MIRRPANE_AUDIO_RATE) {
			r->audio_read_total = write;
			r->audio_read_pos = write % ring_size;
			return count;
		}
		uint64_t data_len = frames * MIRRPANE_AUDIO_CHANNELS * 2;
		uint64_t rec_len = (MIRRPANE_AUDIO_RECORD_HEADER + data_len + 7) & ~(uint64_t)7;
		if (r->audio_read_pos + rec_len > ring_size) {
			r->audio_read_total = write;
			r->audio_read_pos = write % ring_size;
			return count;
		}
		if (write - r->audio_read_total < rec_len)
			break; /* the record is still being committed */
		if (count == max)
			break;
		out[count].timestamp_ns = rec->timestamp_ns;
		out[count].frames = (uint32_t)frames;
		out[count].channels = rec->channels;
		out[count].rate = rec->rate;
		memcpy(out[count].pcm, ring + r->audio_read_pos + MIRRPANE_AUDIO_RECORD_HEADER, (size_t)data_len);
		count++;
		r->audio_read_total += rec_len;
		r->audio_read_pos += rec_len;
		if (r->audio_read_pos == ring_size)
			r->audio_read_pos = 0;
	}
	return count;
}
