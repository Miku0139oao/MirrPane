/*
 * Self-test for the shared-memory reader: builds without OBS and exercises
 * the picture claim protocol and the audio ring against a fake section laid
 * out exactly as backend/internal/obsfeed/obsfeed.go publishes it.
 */
#include "../src/mirrpane_shm.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int failures;

#define CHECK(cond)                                                              \
	do {                                                                     \
		if (!(cond)) {                                                   \
			fprintf(stderr, "%s:%d: CHECK failed: %s\n", __FILE__, __LINE__, #cond); \
			failures++;                                              \
		}                                                                \
	} while (0)

#define SLOT_STRIDE 0x2400000ull

static LONG section_counter;

struct fake_section {
	wchar_t name[128];
	HANDLE mapping;
	uint8_t *base;
	struct mirrpane_header *hdr;
};

static void fill_header(struct mirrpane_header *h, uint64_t slot_stride)
{
	memset(h, 0, MIRRPANE_HEADER_BYTES);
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
	h->producer_pid = GetCurrentProcessId();
	h->generation = 1;
	h->audio_epoch = 1;
}

static bool create_fake_stride(struct fake_section *f, const wchar_t *label, bool valid_header, uint64_t slot_stride)
{
	memset(f, 0, sizeof(*f));
	const uint64_t size = MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)MIRRPANE_SLOT_COUNT * slot_stride;
	LONG n = InterlockedIncrement(&section_counter);
	swprintf(f->name, sizeof(f->name) / sizeof(f->name[0]), L"Local\\MirrPaneOBS-selftest-%ls-%lu-%ld", label,
		 (unsigned long)GetCurrentProcessId(), (long)n);
	f->mapping = CreateFileMappingW(INVALID_HANDLE_VALUE, NULL, PAGE_READWRITE, (DWORD)(size >> 32),
					(DWORD)size, f->name);
	if (!f->mapping)
		return false;
	if (GetLastError() == ERROR_ALREADY_EXISTS) {
		CloseHandle(f->mapping);
		f->mapping = NULL;
		return false;
	}
	f->base = (uint8_t *)MapViewOfFile(f->mapping, FILE_MAP_READ | FILE_MAP_WRITE, 0, 0, (SIZE_T)size);
	if (!f->base) {
		CloseHandle(f->mapping);
		f->mapping = NULL;
		return false;
	}
	f->hdr = (struct mirrpane_header *)f->base;
	if (valid_header) {
		fill_header(f->hdr, slot_stride);
	} else {
		memset(f->hdr, 0, MIRRPANE_HEADER_BYTES);
		f->hdr->magic = 0x1122334455667788ull;
	}
	return true;
}

static bool create_fake(struct fake_section *f, const wchar_t *label, bool valid_header)
{
	return create_fake_stride(f, label, valid_header, SLOT_STRIDE);
}

static void destroy_fake(struct fake_section *f)
{
	if (f->base)
		UnmapViewOfFile(f->base);
	if (f->mapping)
		CloseHandle(f->mapping);
	memset(f, 0, sizeof(*f));
}

static void test_layout(void)
{
	CHECK(sizeof(struct mirrpane_slot) == 64);
	CHECK(sizeof(struct mirrpane_header) == MIRRPANE_HEADER_BYTES);
	CHECK(sizeof(struct mirrpane_audio_record) == MIRRPANE_AUDIO_RECORD_HEADER);
	CHECK(MP_OFFSETOF(struct mirrpane_header, reserved1) == 0x0C0);
	CHECK(MP_OFFSETOF(struct mirrpane_header, reserved1) + 8 == 0x0C8);
	CHECK(MP_OFFSETOF(struct mirrpane_header, reserved1) + 16 == 0x0D0);
	CHECK(MP_OFFSETOF(struct mirrpane_header, reserved1) + 24 == 0x0D8);
	CHECK(MP_OFFSETOF(struct mirrpane_slot, flags) == 0x0C);
	CHECK(MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)MIRRPANE_SLOT_COUNT * SLOT_STRIDE == 0x6C50000ull);
	/* The dedicated virtual-camera section's slot budget is the NV12 picture
	   of the full capacity (0xD80000 = 13.5 MiB), aligned to SlotAlign. */
	CHECK(MIRRPANE_VCAM_SLOT_STRIDE == 0xD80000ull);
	CHECK(MIRRPANE_VCAM_SLOT_STRIDE % MIRRPANE_SLOT_ALIGN == 0);
	CHECK(MIRRPANE_VCAM_SLOT_STRIDE ==
	      (uint64_t)MIRRPANE_SLOT_CAPACITY_WIDTH * MIRRPANE_SLOT_CAPACITY_HEIGHT * 3 / 2);
	CHECK(MIRRPANE_SLOT_DATA_OFFSET + (uint64_t)MIRRPANE_SLOT_COUNT * MIRRPANE_VCAM_SLOT_STRIDE == 0x28D0000ull);
	CHECK(wcscmp(MIRRPANE_OBS_SECTION, L"Local\\MirrPaneOBS") == 0);
	CHECK(wcscmp(MIRRPANE_VCAM_SECTION, L"Local\\MirrPaneVCam") == 0);
	CHECK(wcscmp(MIRRPANE_VCAM_SECTION, MIRRPANE_OBS_SECTION) != 0);
}

static void test_open(void)
{
	struct mirrpane_reader r;
	struct fake_section f;

	/* Missing section. */
	CHECK(!mirrpane_open_named(&r, L"Local\\MirrPaneOBS-selftest-does-not-exist"));
	CHECK(r.hdr == NULL);

	/* Wrong magic is rejected and leaves the reader closed. */
	CHECK(create_fake(&f, L"bad", false));
	CHECK(!mirrpane_open_named(&r, f.name));
	CHECK(r.hdr == NULL && r.base == NULL && r.mapping == NULL);
	destroy_fake(&f);

	/* A valid section opens and reports its producer facts. */
	CHECK(create_fake(&f, L"good", true));
	f.hdr->producer_pid = 4242;
	f.hdr->generation = 9;
	f.hdr->adapter_luid = 0x0000000100001234ull;
	CHECK(mirrpane_open_named(&r, f.name));
	CHECK(r.hdr != NULL && r.hdr->magic == MIRRPANE_OBS_MAGIC);
	CHECK(r.slot_stride == SLOT_STRIDE);
	CHECK(mirrpane_producer_pid(&r) == 4242);
	CHECK(mirrpane_generation(&r) == 9);
	CHECK(mirrpane_adapter_luid(&r) == 0x0000000100001234ull);
	CHECK(mirrpane_publish(&r) == 0);

	/* The texture epoch lives in Reserved1[0] and is read atomically. */
	CHECK(mirrpane_texture_epoch(&r) == 0);
	mirrpane_store64(&f.hdr->reserved1[0], 7);
	CHECK(mirrpane_texture_epoch(&r) == 7);
	CHECK(mirrpane_texture_epoch(NULL) == 0);
	mirrpane_store64(&f.hdr->reserved1[0], 0);

	/* Attach stamps pid, flags and the heartbeat. */
	mirrpane_attach(&r, MIRRPANE_CONSUMER_ATTACHED | MIRRPANE_CONSUMER_WANT_GPU, 111);
	CHECK(f.hdr->consumer_pid == (uint32_t)GetCurrentProcessId());
	CHECK(f.hdr->consumer_flags == (MIRRPANE_CONSUMER_ATTACHED | MIRRPANE_CONSUMER_WANT_GPU));
	CHECK(f.hdr->consumer_ns == 111);
	mirrpane_set_flags(&r, MIRRPANE_CONSUMER_ATTACHED);
	CHECK(f.hdr->consumer_flags == MIRRPANE_CONSUMER_ATTACHED);
	CHECK(mirrpane_consumer_flags(&r) == MIRRPANE_CONSUMER_ATTACHED);
	CHECK(f.hdr->consumer_ns == 111);
	mirrpane_heartbeat(&r, 222);
	CHECK(f.hdr->consumer_ns == 222);
	CHECK(f.hdr->consumer_flags == MIRRPANE_CONSUMER_ATTACHED);

	/* Detach only clears a consumer recorded by this process. */
	f.hdr->consumer_pid = 7;
	mirrpane_detach(&r);
	CHECK(f.hdr->consumer_flags == MIRRPANE_CONSUMER_ATTACHED);
	f.hdr->consumer_pid = (uint32_t)GetCurrentProcessId();
	mirrpane_detach(&r);
	CHECK(f.hdr->consumer_flags == 0);

	mirrpane_close(&r);
	CHECK(r.hdr == NULL && r.base == NULL && r.mapping == NULL);
	destroy_fake(&f);

	/* The dedicated virtual-camera layout opens too and reports its NV12
	   slot budget; a header with any other slot stride is refused. */
	CHECK(create_fake_stride(&f, L"vcam", true, MIRRPANE_VCAM_SLOT_STRIDE));
	CHECK(mirrpane_open_named(&r, f.name));
	CHECK(r.slot_stride == MIRRPANE_VCAM_SLOT_STRIDE);
	mirrpane_close(&r);
	destroy_fake(&f);
	CHECK(create_fake_stride(&f, L"badstride", true, 0x10000ull));
	CHECK(!mirrpane_open_named(&r, f.name));
	CHECK(r.hdr == NULL && r.base == NULL && r.mapping == NULL);
	destroy_fake(&f);

	/* Undersized sections (smaller than header, or valid header with fewer
	   bytes than the declared slots) must be rejected without crashing. */
	{
		struct mirrpane_reader small_r;
		wchar_t tiny_name[128];
		swprintf(tiny_name, sizeof(tiny_name) / sizeof(tiny_name[0]), L"Local\\MirrPaneOBS-selftest-tiny-%lu",
			 (unsigned long)GetCurrentProcessId());
		HANDLE tiny = CreateFileMappingW(INVALID_HANDLE_VALUE, NULL, PAGE_READWRITE, 0, 16, tiny_name);
		CHECK(tiny != NULL);
		if (tiny) {
			CHECK(!mirrpane_open_named(&small_r, tiny_name));
			CHECK(small_r.hdr == NULL);
			CloseHandle(tiny);
		}
		swprintf(tiny_name, sizeof(tiny_name) / sizeof(tiny_name[0]), L"Local\\MirrPaneOBS-selftest-trunc-%lu",
			 (unsigned long)GetCurrentProcessId());
		HANDLE trunc = CreateFileMappingW(INVALID_HANDLE_VALUE, NULL, PAGE_READWRITE, 0, MIRRPANE_HEADER_BYTES,
						  tiny_name);
		CHECK(trunc != NULL);
		if (trunc) {
			uint8_t *tbase = (uint8_t *)MapViewOfFile(trunc, FILE_MAP_READ | FILE_MAP_WRITE, 0, 0,
								  MIRRPANE_HEADER_BYTES);
			CHECK(tbase != NULL);
			if (tbase) {
				fill_header((struct mirrpane_header *)tbase, SLOT_STRIDE);
				CHECK(!mirrpane_open_named(&small_r, tiny_name));
				CHECK(small_r.hdr == NULL);
				UnmapViewOfFile(tbase);
			}
			CloseHandle(trunc);
		}
	}
}

static void test_picture(void)
{
	struct mirrpane_reader r;
	struct mirrpane_picture pic;
	struct fake_section f;
	CHECK(create_fake(&f, L"pic", true));
	CHECK(mirrpane_open_named(&r, f.name));

	/* Nothing published. */
	CHECK(!mirrpane_lock_picture(&r, &pic));

	/* CPU RGBA picture in slot 1. */
	struct mirrpane_slot *slot = &f.hdr->slots[1];
	slot->width = 320;
	slot->height = 240;
	slot->stride = 320 * 4;
	slot->format = MIRRPANE_FORMAT_RGBA;
	slot->frame_seq = 7;
	mirrpane_store64(&f.hdr->publish, (7ull << 2) | 1);
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.width == 320 && pic.height == 240 && pic.stride == 1280);
	CHECK(pic.format == MIRRPANE_FORMAT_RGBA);
	CHECK(pic.seq == 7 && pic.slot == 1);
	CHECK(pic.pixels != NULL && (uint64_t)(pic.pixels - r.base) == MIRRPANE_SLOT_DATA_OFFSET + SLOT_STRIDE);
	CHECK(slot->claim == MIRRPANE_CLAIM_READER);
	CHECK(slot->reader_pid == (uint32_t)GetCurrentProcessId());
	memset(pic.pixels, 0x5a, pic.stride * pic.height);
	CHECK(f.base[MIRRPANE_SLOT_DATA_OFFSET + SLOT_STRIDE + 123] == 0x5a);

	/* The claim blocks the producer while held: it can only claim a free slot. */
	CHECK(InterlockedCompareExchange((volatile LONG *)&slot->claim, MIRRPANE_CLAIM_WRITER, MIRRPANE_CLAIM_FREE) !=
	      MIRRPANE_CLAIM_FREE);
	CHECK(slot->claim == MIRRPANE_CLAIM_READER);

	mirrpane_unlock_picture(&r, &pic, true);
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);
	CHECK(f.hdr->consumer_adopted == 1);
	CHECK(f.hdr->consumer_width == 320 && f.hdr->consumer_height == 240);
	/* Not adopted: claim still released, counters unchanged even when the
	   picture has a different size. */
	slot->width = 100;
	slot->height = 50;
	slot->stride = 400;
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.width == 100 && pic.height == 50);
	mirrpane_unlock_picture(&r, &pic, false);
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);
	CHECK(f.hdr->consumer_adopted == 1);
	CHECK(f.hdr->consumer_width == 320 && f.hdr->consumer_height == 240);
	slot->width = 320;
	slot->height = 240;
	slot->stride = 1280;

	/* A busy slot yields no picture and its claim is left alone. A failed
	   attempt also puts the holder's PID back, so a dead owner's claim is
	   not made to look owned by this live reader. */
	slot->reader_pid = 4242;
	slot->claim = MIRRPANE_CLAIM_WRITER;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_WRITER);
	CHECK(slot->reader_pid == 4242);
	slot->reader_pid = 777;
	slot->claim = MIRRPANE_CLAIM_READER;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_READER);
	CHECK(slot->reader_pid == 777);
	slot->claim = MIRRPANE_CLAIM_FREE;

	/* The slot capacity is a byte budget, not a per-dimension limit: a portrait
	   phone (1080 x 2400) or a wide picture fits as long as the RGBA rows do. */
	slot->width = 1080;
	slot->height = 2400;
	slot->stride = 1080 * 4;
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.width == 1080 && pic.height == 2400 && pic.pixels != NULL);
	mirrpane_unlock_picture(&r, &pic, false);
	slot->width = 5000;
	slot->height = 1887; /* 37,740,000 bytes: the last wide size that fits */
	slot->stride = 5000 * 4;
	CHECK(mirrpane_lock_picture(&r, &pic));
	mirrpane_unlock_picture(&r, &pic, false);

	/* A picture past the slot's bytes is rejected and the claim is returned. */
	slot->width = 5000;
	slot->height = 1888; /* 37,760,000 bytes > 37,748,736 */
	slot->stride = 5000 * 4;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);
	slot->width = 4096;
	slot->height = 2305;
	slot->stride = 4096 * 4;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);
	slot->width = 320;
	slot->height = 240;
	slot->stride = 1280;

	/* Padded stride is not accepted for CPU pictures. */
	slot->stride = 1280 + 64;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);
	slot->stride = 1280;

	/* Retracted picture. */
	mirrpane_store64(&f.hdr->publish, 0);
	CHECK(!mirrpane_lock_picture(&r, &pic));

	/* Out-of-range slot index in the publish word. */
	mirrpane_store64(&f.hdr->publish, (8ull << 2) | 3);
	CHECK(!mirrpane_lock_picture(&r, &pic));

	/* GPU shared texture in slot 2. */
	struct mirrpane_slot *gpu = &f.hdr->slots[2];
	gpu->width = 1920;
	gpu->height = 1080;
	gpu->stride = 1920 * 4;
	gpu->format = MIRRPANE_FORMAT_DXGI_BGRA;
	gpu->shared_handle = 0x1234;
	gpu->frame_seq = 11;
	mirrpane_store64(&f.hdr->publish, (11ull << 2) | 2);
	/* A slot rewritten after the publish word was read carries a newer
	   frame_seq: the stale publish is rejected and the claim returned, so the
	   caller picks up the newer picture on its next call. */
	gpu->frame_seq = 12;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(gpu->claim == MIRRPANE_CLAIM_FREE);
	gpu->frame_seq = 11;
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_DXGI_BGRA && pic.pixels == NULL);
	CHECK(pic.shared_handle == 0x1234 && pic.width == 1920 && pic.height == 1080 && pic.seq == 11 && pic.slot == 2);
	CHECK(gpu->claim == MIRRPANE_CLAIM_READER);
	mirrpane_unlock_picture(&r, &pic, true);
	CHECK(gpu->claim == MIRRPANE_CLAIM_FREE);
	CHECK(f.hdr->consumer_adopted == 2);

	/* A GPU slot without a handle is unusable. */
	gpu->shared_handle = 0;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(gpu->claim == MIRRPANE_CLAIM_FREE);

	/* NV12 picture in slot 0: tightly packed luma then interleaved chroma,
	   stride == width, BT.709 studio colour in slot->flags. */
	struct mirrpane_slot *nv = &f.hdr->slots[0];
	nv->width = 8;
	nv->height = 6;
	nv->stride = 8;
	nv->format = MIRRPANE_FORMAT_NV12;
	nv->flags = MIRRPANE_NV12_COLOR_BT709_STUDIO;
	nv->frame_seq = 21;
	mirrpane_store64(&f.hdr->publish, (21ull << 2) | 0);
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_NV12 && pic.color == MIRRPANE_NV12_COLOR_BT709_STUDIO);
	CHECK(pic.width == 8 && pic.height == 6 && pic.stride == 8 && pic.seq == 21 && pic.slot == 0);
	CHECK(pic.pixels != NULL && pic.uv != NULL && pic.uv == pic.pixels + 48);
	CHECK((uint64_t)(pic.pixels - r.base) == MIRRPANE_SLOT_DATA_OFFSET);
	memset(pic.pixels, 0x42, 48);
	memset(pic.uv, 0x84, 24);
	CHECK(f.base[MIRRPANE_SLOT_DATA_OFFSET] == 0x42 && f.base[MIRRPANE_SLOT_DATA_OFFSET + 48] == 0x84);
	CHECK(f.base[MIRRPANE_SLOT_DATA_OFFSET + 72] == 0x00); /* payload ends at w*h*3/2 */
	mirrpane_unlock_picture(&r, &pic, true);
	CHECK(nv->claim == MIRRPANE_CLAIM_FREE);
	CHECK(f.hdr->consumer_adopted == 3 && f.hdr->consumer_width == 8 && f.hdr->consumer_height == 6);

	/* Invalid NV12 slots are refused and the claim returned: odd dimensions,
	   stride other than width, wrong colour flags, and payload past the slot. */
	nv->width = 7;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(nv->claim == MIRRPANE_CLAIM_FREE);
	nv->width = 8;
	nv->height = 5;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	nv->height = 6;
	nv->stride = 16;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	nv->stride = 8;
	nv->flags = 0;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	nv->flags = 2;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	nv->flags = MIRRPANE_NV12_COLOR_BT709_STUDIO;
	nv->width = 0;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	nv->width = 8;
	CHECK(mirrpane_lock_picture(&r, &pic));
	mirrpane_unlock_picture(&r, &pic, false);
	/* A 1080p NV12 picture fits the slot (1080 x 2400 x 1.5 = 3.9 MB); a
	   picture whose NV12 payload exceeds the byte budget is refused. */
	nv->width = 1080;
	nv->height = 2400;
	nv->stride = 1080;
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.uv == pic.pixels + 1080 * 2400);
	mirrpane_unlock_picture(&r, &pic, false);
	nv->width = 8192;
	nv->height = 4096;
	nv->stride = 8192; /* 50,331,648 bytes > 37,748,736 */
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(nv->claim == MIRRPANE_CLAIM_FREE);
	/* Huge 32-bit dimensions whose w*h*3/2 would wrap uint64 must be refused
	   by the dimension cap, never accepted with an out-of-range chroma pointer. */
	nv->width = 0xAAAB5496u;
	nv->height = 0xFFFF0120u;
	nv->stride = nv->width;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(nv->claim == MIRRPANE_CLAIM_FREE);
	nv->flags = 0;
	mirrpane_store64(&f.hdr->publish, 0);

	mirrpane_close(&r);
	destroy_fake(&f);
}

/* The dedicated virtual-camera section holds tightly packed NV12 pictures of
   the full capacity per slot (a full 4096x2304 NV12 picture fits exactly) and
   CPU RGBA within the same byte budget; anything past it is refused. */
static void test_vcam_section(void)
{
	struct mirrpane_reader r;
	struct mirrpane_picture pic;
	struct fake_section f;
	CHECK(create_fake_stride(&f, L"vcampic", true, MIRRPANE_VCAM_SLOT_STRIDE));
	CHECK(mirrpane_open_named(&r, f.name));
	CHECK(r.slot_stride == MIRRPANE_VCAM_SLOT_STRIDE);

	struct mirrpane_slot *slot = &f.hdr->slots[0];
	slot->width = 4096;
	slot->height = 2304;
	slot->stride = 4096;
	slot->format = MIRRPANE_FORMAT_NV12;
	slot->flags = MIRRPANE_NV12_COLOR_BT709_STUDIO;
	slot->frame_seq = 3;
	mirrpane_store64(&f.hdr->publish, (3ull << 2) | 0);
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_NV12 && pic.width == 4096 && pic.height == 2304 && pic.stride == 4096);
	CHECK(pic.pixels == r.base + MIRRPANE_SLOT_DATA_OFFSET);
	CHECK(pic.uv == pic.pixels + 4096ull * 2304);
	mirrpane_unlock_picture(&r, &pic, false);

	/* Slots 1 and 2 sit one and two VCAM strides from the data offset, so a
	   full-capacity picture in the last slot ends at the mapping's end. */
	struct mirrpane_slot *slot1 = &f.hdr->slots[1];
	slot1->width = 32;
	slot1->height = 16;
	slot1->stride = 32 * 4;
	slot1->format = MIRRPANE_FORMAT_RGBA;
	slot1->flags = 0;
	slot1->frame_seq = 4;
	mirrpane_store64(&f.hdr->publish, (4ull << 2) | 1);
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_RGBA && pic.slot == 1 && pic.seq == 4);
	CHECK(pic.pixels == r.base + MIRRPANE_SLOT_DATA_OFFSET + MIRRPANE_VCAM_SLOT_STRIDE);
	memset(pic.pixels, 0x33, 32 * 4 * 16);
	CHECK(f.base[MIRRPANE_SLOT_DATA_OFFSET + MIRRPANE_VCAM_SLOT_STRIDE + 32 * 4 * 16 - 1] == 0x33);
	mirrpane_unlock_picture(&r, &pic, true);

	struct mirrpane_slot *slot2 = &f.hdr->slots[2];
	slot2->width = 64;
	slot2->height = 36;
	slot2->stride = 64;
	slot2->format = MIRRPANE_FORMAT_NV12;
	slot2->flags = MIRRPANE_NV12_COLOR_BT709_STUDIO;
	slot2->frame_seq = 5;
	mirrpane_store64(&f.hdr->publish, (5ull << 2) | 2);
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_NV12 && pic.slot == 2 && pic.seq == 5);
	CHECK(pic.pixels == r.base + MIRRPANE_SLOT_DATA_OFFSET + 2ull * MIRRPANE_VCAM_SLOT_STRIDE);
	CHECK(pic.uv == pic.pixels + 64ull * 36);
	memset(pic.pixels, 0x11, 64 * 36);
	memset(pic.uv, 0x22, 64 * 18);
	CHECK(f.base[MIRRPANE_SLOT_DATA_OFFSET + 2 * MIRRPANE_VCAM_SLOT_STRIDE + 64 * 36 + 64 * 18 - 1] == 0x22);
	mirrpane_unlock_picture(&r, &pic, true);
	mirrpane_store64(&f.hdr->publish, (3ull << 2) | 0);

	/* One extra luma row past the capacity no longer fits (4098 x 2304 NV12
	   is 14,162,688 bytes > 0xD80000). */
	slot->width = 4098;
	slot->stride = 4098;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);

	/* RGBA shares the byte budget: a 1080p RGBA fallback picture fits, a
	   2560x1440 one (14,745,600 bytes) is refused. */
	slot->width = 1920;
	slot->height = 1080;
	slot->stride = 1920 * 4;
	slot->format = MIRRPANE_FORMAT_RGBA;
	slot->flags = 0;
	CHECK(mirrpane_lock_picture(&r, &pic));
	CHECK(pic.format == MIRRPANE_FORMAT_RGBA && pic.pixels == r.base + MIRRPANE_SLOT_DATA_OFFSET);
	mirrpane_unlock_picture(&r, &pic, false);
	slot->width = 2560;
	slot->height = 1440;
	slot->stride = 2560 * 4;
	CHECK(!mirrpane_lock_picture(&r, &pic));
	CHECK(slot->claim == MIRRPANE_CLAIM_FREE);

	mirrpane_close(&r);
	destroy_fake(&f);
}

static void test_vcam_request(void)
{
	struct mirrpane_reader r;
	struct fake_section f;
	CHECK(create_fake(&f, L"vcamreq", true));
	CHECK(mirrpane_open_named(&r, f.name));

	/* The request word layout: width bits 0..15, height 16..31, format
	   32..35, version 1 at 40..47, low 16 bits of the pid at 48..63. */
	const uint32_t pid = GetCurrentProcessId();
	CHECK(mirrpane_vcam_request_word(1920, 1080, MIRRPANE_VCAM_FORMAT_NV12, pid) ==
	      (1920ull | (1080ull << 16) | (1ull << 40) | ((uint64_t)(pid & 0xFFFFu) << 48)));
	CHECK(mirrpane_vcam_request_word(64, 36, MIRRPANE_VCAM_FORMAT_RGB24, 0x1234) ==
	      (64ull | (36ull << 16) | (2ull << 32) | (1ull << 40) | (0x1234ull << 48)));
	CHECK(MIRRPANE_VCAM_FORMAT_NV12 == 0 && MIRRPANE_VCAM_FORMAT_YUY2 == 1 && MIRRPANE_VCAM_FORMAT_RGB24 == 2);

	mirrpane_vcam_set_request(&r, 1280, 720, MIRRPANE_VCAM_FORMAT_YUY2);
	CHECK(mirrpane_load64(&f.hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD]) ==
	      mirrpane_vcam_request_word(1280, 720, MIRRPANE_VCAM_FORMAT_YUY2, pid));
	CHECK(mirrpane_load64(&f.hdr->reserved1[1]) == 0 && mirrpane_load64(&f.hdr->reserved1[2]) == 0);
	CHECK(mirrpane_load32(&f.hdr->consumer_flags) == 0);

	/* Detach clears the request together with this process's attach word. */
	mirrpane_vcam_attach(&r, MIRRPANE_VCAM_ATTACHED, 500);
	mirrpane_vcam_detach(&r);
	CHECK(mirrpane_load64(&f.hdr->reserved1[1]) == 0);
	CHECK(mirrpane_load64(&f.hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD]) == 0);

	/* A foreign attach word is left alone, request included. */
	const uint64_t foreign = ((uint64_t)MIRRPANE_VCAM_ATTACHED << 32) | 424242u;
	mirrpane_store64(&f.hdr->reserved1[1], foreign);
	mirrpane_vcam_set_request(&r, 640, 480, MIRRPANE_VCAM_FORMAT_NV12);
	mirrpane_vcam_detach(&r);
	CHECK(mirrpane_load64(&f.hdr->reserved1[1]) == foreign);
	CHECK(mirrpane_load64(&f.hdr->reserved1[MIRRPANE_VCAM_REQUEST_WORD]) ==
	      mirrpane_vcam_request_word(640, 480, MIRRPANE_VCAM_FORMAT_NV12, pid));

	/* NULL reader is a no-op. */
	mirrpane_vcam_set_request(NULL, 1, 1, 0);

	mirrpane_close(&r);
	destroy_fake(&f);
}

static uint64_t record_len(uint32_t frames)
{
	return (MIRRPANE_AUDIO_RECORD_HEADER + (uint64_t)frames * MIRRPANE_AUDIO_CHANNELS * 2 + 7) & ~(uint64_t)7;
}

static uint64_t put_record(uint8_t *ring, uint64_t pos, uint64_t ts, uint32_t frames, uint8_t fill)
{
	struct mirrpane_audio_record *rec = (struct mirrpane_audio_record *)(ring + pos);
	memset(rec, 0, sizeof(*rec));
	rec->magic = MIRRPANE_AUDIO_RECORD_MAGIC;
	rec->timestamp_ns = ts;
	rec->frames = frames;
	rec->channels = MIRRPANE_AUDIO_CHANNELS;
	rec->rate = MIRRPANE_AUDIO_RATE;
	uint64_t data_len = (uint64_t)frames * MIRRPANE_AUDIO_CHANNELS * 2;
	memset(ring + pos + MIRRPANE_AUDIO_RECORD_HEADER, fill, (size_t)data_len);
	return record_len(frames);
}

static void put_skip(uint8_t *ring, uint64_t pos)
{
	struct mirrpane_audio_record *rec = (struct mirrpane_audio_record *)(ring + pos);
	memset(rec, 0, sizeof(*rec));
	rec->magic = MIRRPANE_AUDIO_RECORD_MAGIC;
	rec->flags = MIRRPANE_AUDIO_RECORD_FLAG_SKIP;
}

static uint8_t pcm_byte(const struct mirrpane_audio_chunk *chunk, size_t i)
{
	return ((const uint8_t *)chunk->pcm)[i];
}

static void test_audio(void)
{
	struct mirrpane_reader r;
	struct mirrpane_audio_chunk chunks[8];
	struct fake_section f;
	CHECK(create_fake(&f, L"audio", true));
	CHECK(mirrpane_open_named(&r, f.name));
	uint8_t *ring = f.base + MIRRPANE_AUDIO_OFFSET;
	uint64_t pos = 0;
	uint64_t total = 0;

	/* Empty ring. */
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);

	/* One record, read back with its timestamp and payload. */
	uint64_t rec_len = put_record(ring, pos, 5000, 4, 0xa1);
	pos += rec_len;
	total += rec_len;
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 5000 && chunks[0].frames == 4);
	CHECK(chunks[0].channels == 2 && chunks[0].rate == 48000);
	for (int i = 0; i < 16; i++)
		CHECK(pcm_byte(&chunks[0], (size_t)i) == 0xa1);
	/* The PCM was copied out of the ring: overwriting the ring afterwards
	   leaves the chunk intact. */
	memset(ring + MIRRPANE_AUDIO_RECORD_HEADER, 0, 16);
	for (int i = 0; i < 16; i++)
		CHECK(pcm_byte(&chunks[0], (size_t)i) == 0xa1);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);

	/* A record whose bytes are not all committed yet waits. */
	rec_len = put_record(ring, pos, 6000, 4, 0xb2);
	mirrpane_store64(&f.hdr->audio_write, total + MIRRPANE_AUDIO_RECORD_HEADER);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	mirrpane_store64(&f.hdr->audio_write, total + rec_len);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 6000 && pcm_byte(&chunks[0], 15) == 0xb2);
	pos += rec_len;
	total += rec_len;

	/* The max limit leaves the remaining records for the next call. */
	uint64_t len_a = put_record(ring, pos, 7000, 2, 0xc3);
	pos += len_a;
	uint64_t len_b = put_record(ring, pos, 8000, 2, 0xd4);
	pos += len_b;
	total += len_a + len_b;
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 1) == 1);
	CHECK(chunks[0].timestamp_ns == 7000);
	CHECK(mirrpane_read_audio(&r, chunks, 1) == 1);
	CHECK(chunks[0].timestamp_ns == 8000);
	CHECK(mirrpane_read_audio(&r, chunks, 1) == 0);

	/* Wrap: keep producing 4096-frame records and reading each one; the
	   producer pads the tail of the ring with a skip record when the next
	   record does not fit. */
	bool saw_skip = false;
	for (int i = 0; i < 40; i++) {
		uint64_t len = record_len(4096);
		if (pos + len > MIRRPANE_AUDIO_RING_BYTES) {
			put_skip(ring, pos);
			total += MIRRPANE_AUDIO_RING_BYTES - pos;
			pos = 0;
			saw_skip = true;
		}
		len = put_record(ring, pos, 100000 + (uint64_t)i, 4096, (uint8_t)i);
		pos += len;
		if (pos == MIRRPANE_AUDIO_RING_BYTES)
			pos = 0;
		total += len;
		mirrpane_store64(&f.hdr->audio_write, total);
		CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
		CHECK(chunks[0].timestamp_ns == 100000 + (uint64_t)i && chunks[0].frames == 4096);
		CHECK(pcm_byte(&chunks[0], 0) == (uint8_t)i && pcm_byte(&chunks[0], 4096 * 4 - 1) == (uint8_t)i);
		CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	}
	CHECK(saw_skip);

	/* Overrun: more than a ring of audio waiting drops the backlog and
	   resynchronises at the next record. */
	for (int i = 0; i < 20; i++) {
		uint64_t len = record_len(4096);
		if (pos + len > MIRRPANE_AUDIO_RING_BYTES) {
			put_skip(ring, pos);
			total += MIRRPANE_AUDIO_RING_BYTES - pos;
			pos = 0;
		}
		len = put_record(ring, pos, 200000 + (uint64_t)i, 4096, 0x77);
		pos += len;
		if (pos == MIRRPANE_AUDIO_RING_BYTES)
			pos = 0;
		total += len;
	}
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	rec_len = put_record(ring, pos, 300000, 8, 0x99);
	pos += rec_len;
	total += rec_len;
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 300000 && chunks[0].frames == 8 && pcm_byte(&chunks[0], 0) == 0x99);

	/* Near-overrun: once half a ring is unread the producer is about to lap
	   the reader, so the backlog is dropped before any record can be
	   overwritten mid-read. 9 x 4096-frame records are 147,744 bytes: less
	   than the ring holds, more than the ring minus the margin. */
	for (int i = 0; i < 9; i++) {
		uint64_t len = record_len(4096);
		if (pos + len > MIRRPANE_AUDIO_RING_BYTES) {
			put_skip(ring, pos);
			total += MIRRPANE_AUDIO_RING_BYTES - pos;
			pos = 0;
		}
		len = put_record(ring, pos, 250000 + (uint64_t)i, 4096, 0x66);
		pos += len;
		if (pos == MIRRPANE_AUDIO_RING_BYTES)
			pos = 0;
		total += len;
	}
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	rec_len = put_record(ring, pos, 260000, 8, 0x55);
	pos += rec_len;
	total += rec_len;
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 260000 && pcm_byte(&chunks[0], 0) == 0x55);

	/* A corrupt record header drops the rest and resynchronises. */
	mirrpane_store32(ring + pos, 0xdeadbeefu);
	mirrpane_store64(&f.hdr->audio_write, total + MIRRPANE_AUDIO_RECORD_HEADER);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	total += MIRRPANE_AUDIO_RECORD_HEADER;
	pos += MIRRPANE_AUDIO_RECORD_HEADER;
	rec_len = put_record(ring, pos, 400000, 8, 0x42);
	pos += rec_len;
	total += rec_len;
	mirrpane_store64(&f.hdr->audio_write, total);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 400000 && pcm_byte(&chunks[0], 0) == 0x42);

	/* A new audio epoch restarts the timeline at the beginning of the ring. */
	mirrpane_store32(&f.hdr->audio_epoch, 2);
	mirrpane_store64(&f.hdr->audio_write, 0);
	rec_len = put_record(ring, 0, 500000, 8, 0x24);
	mirrpane_store64(&f.hdr->audio_write, rec_len);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 1);
	CHECK(chunks[0].timestamp_ns == 500000 && chunks[0].frames == 8 && pcm_byte(&chunks[0], 0) == 0x24);

	/* A skip record whose padding exceeds unread bytes must resync instead of
	   underflowing write - audio_read_total. */
	mirrpane_store32(&f.hdr->audio_epoch, 3);
	mirrpane_store64(&f.hdr->audio_write, 0);
	put_skip(ring, 0);
	mirrpane_store64(&f.hdr->audio_write, MIRRPANE_AUDIO_RECORD_HEADER);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	CHECK(r.audio_read_total == MIRRPANE_AUDIO_RECORD_HEADER);

	/* A read cursor within the last 31 bytes of the ring must resync without
	   reading a record header past the end of the ring. */
	r.audio_read_pos = MIRRPANE_AUDIO_RING_BYTES - 16;
	r.audio_read_total = MIRRPANE_AUDIO_RING_BYTES - 64;
	mirrpane_store64(&f.hdr->audio_write, MIRRPANE_AUDIO_RING_BYTES);
	CHECK(mirrpane_read_audio(&r, chunks, 8) == 0);
	CHECK(r.audio_read_total == MIRRPANE_AUDIO_RING_BYTES);

	mirrpane_close(&r);
	destroy_fake(&f);
}

static void test_gpu_retry(void)
{
	/* A CPU commit clears the header's adapter LUID: zero must not look like
	   a different adapter, or a failed GPU open would be retried forever. */
	CHECK(!mirrpane_gpu_retry_due(0, 0x1234));
	CHECK(!mirrpane_gpu_retry_due(0, 0));
	CHECK(!mirrpane_gpu_retry_due(0x1234, 0x1234));
	CHECK(mirrpane_gpu_retry_due(0x5678, 0x1234));
	CHECK(mirrpane_gpu_retry_due(0x1234, 0));
}

int main(void)
{
	test_layout();
	test_open();
	test_picture();
	test_vcam_section();
	test_vcam_request();
	test_audio();
	test_gpu_retry();
	if (failures) {
		fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	printf("mirrpane_shm self-test passed\n");
	return 0;
}
