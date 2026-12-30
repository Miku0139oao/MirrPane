/*
 * MirrPane OBS source: shows the MirrPane receiver's shared-memory pictures
 * and plays its PCM audio, with no encode, network stream or FFmpeg probe in
 * between.
 *
 * The source is a synchronous OBS source. video_render() stamps the plugin
 * heartbeat, reads the newest published picture and draws it: either a CPU
 * RGBA upload into a dynamic texture, or, when the decoder runs D3D11VA on the
 * same adapter as OBS, a DXGI shared BGRA texture opened with
 * gs_texture_open_shared() and sampled with no CPU copy at all. A worker
 * thread forwards the PCM records of the shared audio ring to
 * obs_source_output_audio().
 *
 * The shared-memory protocol lives in mirrpane_shm.c/.h and is mirrored from
 * backend/internal/obsfeed/obsfeed.go.
 */
#include <obs-module.h>
#include <graphics/graphics.h>
#include <util/platform.h>

#include <process.h>
#include <string.h>

#include "mirrpane_shm.h"

#define MP_SOURCE_ID "mirrpane_source"
#define MP_SOURCE_NAME "鏡屏 MirrPane（低延遲）"

/* How often to retry opening the section while the receiver is not running. */
#define MP_OPEN_RETRY_NS 250000000ull
/* How often to check that the producer process is still alive. */
#define MP_PROC_CHECK_NS 250000000ull
/* Audio worker wake-up interval when the frame event is unavailable. */
#define MP_AUDIO_WAIT_MS 20

/* Size reported before the first picture so the source has a usable box in
   the scene while MirrPane is not mirroring yet. */
#define MP_FALLBACK_WIDTH 1920u
#define MP_FALLBACK_HEIGHT 1080u

/* How many opened DXGI shared textures to keep. The decoder alternates two
   textures per OBS section slot (six handles for the three slots); the spare
   entries absorb a handle change before the producer's texture epoch bump
   flushes the cache. */
#define MP_TEX_CACHE_SIZE 8

struct mp_tex_entry {
	gs_texture_t *tex;
	uint64_t handle;
	uint32_t width;
	uint32_t height;
	uint64_t stamp; /* use order, for evicting the least recently used */
};

struct mirrpane_source {
	obs_source_t *source;

	/* Guards reader open/attach against the audio thread. Once open the
	   mapping stays valid until destroy. */
	SRWLOCK lock;
	struct mirrpane_reader reader;
	uint64_t next_open_attempt_ns;

	/* Producer process liveness (graphics thread). */
	HANDLE producer_proc;
	uint32_t producer_pid;
	uint64_t next_proc_check_ns;
	bool producer_alive;

	/* Graphics thread only (hide/deactivate flush the cache under the
	   graphics lock, which serialises them against video_render). */
	gs_texture_t *tex; /* current picture: owned CPU upload or borrowed cache entry */
	bool tex_owned;
	uint64_t tex_seq;
	uint32_t tex_w;
	uint32_t tex_h;
	uint32_t tex_format;
	uint64_t tex_epoch; /* last texture epoch seen in the header */
	uint64_t tex_clock; /* cache LRU stamps */
	struct mp_tex_entry tex_cache[MP_TEX_CACHE_SIZE];
	uint64_t generation;
	volatile LONG want_gpu;
	volatile LONG64 gpu_failed_luid;
	LONG width;
	LONG height;

	/* Settings and audio worker. */
	volatile LONG audio_enabled;
	HANDLE stop_event;
	HANDLE wake_event;
	HANDLE thread;
};

static const char *mirrpane_get_name(void *unused)
{
	UNUSED_PARAMETER(unused);
	return MP_SOURCE_NAME;
}

/* Opens the shared section if the receiver has created it. */
static bool ensure_open(struct mirrpane_source *s, uint64_t now_ns)
{
	AcquireSRWLockShared(&s->lock);
	bool ok = s->reader.hdr != NULL;
	uint64_t next_try = s->next_open_attempt_ns;
	ReleaseSRWLockShared(&s->lock);
	if (ok)
		return true;
	if (now_ns < next_try)
		return false;

	AcquireSRWLockExclusive(&s->lock);
	ok = s->reader.hdr != NULL;
	if (!ok && now_ns >= s->next_open_attempt_ns) {
		s->next_open_attempt_ns = now_ns + MP_OPEN_RETRY_NS;
		ok = mirrpane_open(&s->reader);
		if (ok) {
			InterlockedExchange(&s->want_gpu, 1);
			mirrpane_attach(&s->reader, MIRRPANE_CONSUMER_ATTACHED | MIRRPANE_CONSUMER_WANT_GPU, now_ns);
			blog(LOG_INFO, "[MirrPane] attached to shared memory (producer pid %u)",
			     mirrpane_producer_pid(&s->reader));
		}
	}
	ReleaseSRWLockExclusive(&s->lock);
	return ok;
}

/* Reports whether the process that owns the section still runs. force skips
   the throttle, for callers that must know right now. */
static bool producer_alive(struct mirrpane_source *s, uint64_t now_ns, bool force)
{
	uint32_t pid = mirrpane_producer_pid(&s->reader);
	if (pid == 0)
		return false;
	if (!force && s->producer_pid == pid && now_ns < s->next_proc_check_ns)
		return s->producer_alive;
	s->next_proc_check_ns = now_ns + MP_PROC_CHECK_NS;
	if (s->producer_proc && s->producer_pid != pid) {
		CloseHandle(s->producer_proc);
		s->producer_proc = NULL;
	}
	if (!s->producer_proc) {
		s->producer_proc = OpenProcess(SYNCHRONIZE, FALSE, pid);
		s->producer_pid = pid;
		if (!s->producer_proc) {
			/* No such process means the receiver is gone. Any other
			   error (for example access denied for an elevated
			   receiver) means we cannot tell, so keep trusting it. */
			s->producer_alive = GetLastError() != ERROR_INVALID_PARAMETER;
			return s->producer_alive;
		}
	}
	s->producer_alive = WaitForSingleObject(s->producer_proc, 0) != WAIT_OBJECT_0;
	return s->producer_alive;
}

/* Drops the currently displayed texture. An owned CPU upload texture is
   destroyed; a texture borrowed from the shared-texture cache stays alive
   because the cache owns it. */
static void clear_texture(struct mirrpane_source *s)
{
	if (s->tex && s->tex_owned)
		gs_texture_destroy(s->tex);
	s->tex = NULL;
	s->tex_owned = false;
	s->tex_seq = 0;
	s->tex_w = 0;
	s->tex_h = 0;
	s->tex_format = 0;
	mirrpane_store32(&s->width, 0);
	mirrpane_store32(&s->height, 0);
}

/* Destroys every cached shared texture. A picture currently borrowed from the
   cache is forgotten and re-adopted on the next render. The caller must hold
   the graphics context. */
static void flush_texture_cache(struct mirrpane_source *s)
{
	if (s->tex && !s->tex_owned) {
		s->tex = NULL;
		s->tex_seq = 0;
		s->tex_w = 0;
		s->tex_h = 0;
		s->tex_format = 0;
		mirrpane_store32(&s->width, 0);
		mirrpane_store32(&s->height, 0);
	}
	for (size_t i = 0; i < MP_TEX_CACHE_SIZE; i++) {
		if (s->tex_cache[i].tex)
			gs_texture_destroy(s->tex_cache[i].tex);
		s->tex_cache[i] = (struct mp_tex_entry){0};
	}
}

/* Drops the current picture and every cached shared texture. */
static void drop_picture(struct mirrpane_source *s)
{
	flush_texture_cache(s);
	clear_texture(s);
}

static struct mp_tex_entry *cache_find(struct mirrpane_source *s, uint64_t handle, uint32_t width, uint32_t height)
{
	for (size_t i = 0; i < MP_TEX_CACHE_SIZE; i++) {
		struct mp_tex_entry *e = &s->tex_cache[i];
		if (e->tex && e->handle == handle && e->width == width && e->height == height) {
			e->stamp = ++s->tex_clock;
			return e;
		}
	}
	return NULL;
}

/* Stores an opened shared texture, evicting the least recently used entry when
   the cache is full. The caller has already dropped any reference to the
   evicted entry (s->tex is not borrowed while this runs). */
static struct mp_tex_entry *cache_insert(struct mirrpane_source *s, gs_texture_t *tex, uint64_t handle,
					 uint32_t width, uint32_t height)
{
	struct mp_tex_entry *slot = &s->tex_cache[0];
	for (size_t i = 0; i < MP_TEX_CACHE_SIZE; i++) {
		struct mp_tex_entry *e = &s->tex_cache[i];
		if (!e->tex) {
			slot = e;
			break;
		}
		if (e->stamp < slot->stamp)
			slot = e;
	}
	if (slot->tex)
		gs_texture_destroy(slot->tex);
	slot->tex = tex;
	slot->handle = handle;
	slot->width = width;
	slot->height = height;
	slot->stamp = ++s->tex_clock;
	return slot;
}

static bool adopt_gpu(struct mirrpane_source *s, const struct mirrpane_picture *pic)
{
	if (!InterlockedCompareExchange(&s->want_gpu, 0, 0) || pic->shared_handle > 0xFFFFFFFFull)
		return false;
	uint64_t handle = pic->shared_handle;
	uint32_t width = pic->width;
	uint32_t height = pic->height;
	/* A different picture size means the decoder allocated new textures. */
	if (s->tex_w != 0 && (s->tex_w != width || s->tex_h != height))
		flush_texture_cache(s);
	struct mp_tex_entry *entry = cache_find(s, handle, width, height);
	if (!entry) {
		gs_texture_t *tex = gs_texture_open_shared((uint32_t)handle);
		if (!tex) {
			/* The handle may have been released since it was published:
			   drop every cached open so the next picture opens fresh. */
			flush_texture_cache(s);
			/* A receiver that exited just now leaves a handle that can no
			   longer be opened; that is not a GPU incompatibility. */
			if (!producer_alive(s, os_gettime_ns(), true))
				return false;
			/* The OBS device cannot open the decoder's shared texture,
			   typically because it runs on a different adapter. Use CPU
			   pictures until the producer's adapter changes or the source
			   is activated again. */
			InterlockedExchange(&s->want_gpu, 0);
			mirrpane_store64(&s->gpu_failed_luid, mirrpane_adapter_luid(&s->reader));
			blog(LOG_WARNING, "[MirrPane] cannot open the shared GPU texture; using CPU pictures");
			return false;
		}
		/* Destroy an owned CPU upload texture and forget a borrowed cached
		   one before inserting, so an eviction cannot leave s->tex dangling. */
		clear_texture(s);
		entry = cache_insert(s, tex, handle, width, height);
	} else {
		clear_texture(s);
	}
	s->tex = entry->tex;
	s->tex_owned = false;
	s->tex_w = width;
	s->tex_h = height;
	s->tex_format = pic->format;
	return true;
}

static bool adopt_cpu(struct mirrpane_source *s, const struct mirrpane_picture *pic)
{
	/* A CPU picture replaces the GPU zero-copy path: the decoder may release
	   its shared textures from now on, so cached opens are not kept. */
	flush_texture_cache(s);
	if (!s->tex || !s->tex_owned || s->tex_format != MIRRPANE_FORMAT_RGBA || s->tex_w != pic->width ||
	    s->tex_h != pic->height) {
		gs_texture_t *tex = gs_texture_create(pic->width, pic->height, GS_RGBA, 1, NULL, GS_DYNAMIC);
		if (!tex)
			return false;
		clear_texture(s);
		s->tex = tex;
		s->tex_owned = true;
		s->tex_w = pic->width;
		s->tex_h = pic->height;
		s->tex_format = MIRRPANE_FORMAT_RGBA;
	}
	gs_texture_set_image(s->tex, pic->pixels, pic->stride, false);
	return true;
}

/* Draws the current texture the way OBS's image source does: the pixels are
   sRGB-encoded, so sample through the sRGB view into the sRGB framebuffer. */
static void draw_texture(struct mirrpane_source *s, gs_effect_t *effect)
{
	if (!s->tex || !effect)
		return;
	const bool previous = gs_framebuffer_srgb_enabled();
	gs_enable_framebuffer_srgb(true);
	gs_blend_state_push();
	gs_blend_function(GS_BLEND_ONE, GS_BLEND_INVSRCALPHA);
	gs_eparam_t *param = gs_effect_get_param_by_name(effect, "image");
	gs_effect_set_texture_srgb(param, s->tex);
	gs_draw_sprite(s->tex, 0, s->tex_w, s->tex_h);
	gs_blend_state_pop();
	gs_enable_framebuffer_srgb(previous);
}

static void mirrpane_render(void *data, gs_effect_t *effect)
{
	struct mirrpane_source *s = data;
	uint64_t now = os_gettime_ns();
	if (!ensure_open(s, now)) {
		drop_picture(s);
		return;
	}
	struct mirrpane_reader *r = &s->reader;

	uint64_t gen = mirrpane_generation(r);
	if (gen != s->generation) {
		/* A restarted receiver reused the section: forget the old
		   picture and retry the GPU path. */
		s->generation = gen;
		drop_picture(s);
		InterlockedExchange(&s->want_gpu, 1);
		s->producer_pid = 0;
		s->next_proc_check_ns = 0;
	}
	if (!producer_alive(s, now, false)) {
		drop_picture(s);
		return;
	}

	/* Retry the GPU path when the producer's adapter changed. A CPU commit
	   clears the header's adapter LUID, so zero means "unknown", not a
	   different adapter: retrying on it would undo a failed GPU open on every
	   CPU picture. */
	if (!InterlockedCompareExchange(&s->want_gpu, 0, 0) &&
	    mirrpane_gpu_retry_due(mirrpane_adapter_luid(r), mirrpane_load64(&s->gpu_failed_luid)))
		InterlockedExchange(&s->want_gpu, 1);

	/* Compare against the header rather than a cached copy: another source
	   instance in this OBS process detaching clears the shared flags word,
	   and this instance must stamp them again. */
	uint32_t flags =
		MIRRPANE_CONSUMER_ATTACHED | (InterlockedCompareExchange(&s->want_gpu, 0, 0) ? MIRRPANE_CONSUMER_WANT_GPU : 0);
	if (mirrpane_consumer_flags(r) != flags)
		mirrpane_set_flags(r, flags);
	/* The producer publishes only while this heartbeat is fresh. */
	mirrpane_heartbeat(r, now);

	/* The producer bumps the texture epoch whenever it may release or replace
	   the shared textures it published. Cached opens of those handles are
	   stale from then on: Windows can recycle a released handle value for a
	   new texture while OBS's open reference keeps the old one alive. */
	uint64_t epoch = mirrpane_texture_epoch(r);
	if (epoch != s->tex_epoch) {
		s->tex_epoch = epoch;
		flush_texture_cache(s);
	}

	uint64_t publish = mirrpane_publish(r);
	if (publish == 0) {
		drop_picture(s);
		return;
	}
	uint64_t seq = publish >> 2;
	if (seq != s->tex_seq) {
		struct mirrpane_picture pic;
		if (mirrpane_lock_picture(r, &pic)) {
			bool adopted = false;
			if (pic.format == MIRRPANE_FORMAT_DXGI_BGRA)
				adopted = adopt_gpu(s, &pic);
			else if (pic.format == MIRRPANE_FORMAT_RGBA)
				adopted = adopt_cpu(s, &pic);
			if (adopted) {
				/* pic.seq is the publish word lock_picture actually read,
				   which may be newer than the one loaded above. */
				s->tex_seq = pic.seq;
				mirrpane_store32(&s->width, pic.width);
				mirrpane_store32(&s->height, pic.height);
			}
			mirrpane_unlock_picture(r, &pic, adopted);
		}
	}
	draw_texture(s, effect);
}

static uint32_t mirrpane_get_width(void *data)
{
	struct mirrpane_source *s = data;
	LONG w = InterlockedCompareExchange(&s->width, 0, 0);
	return w > 0 ? (uint32_t)w : MP_FALLBACK_WIDTH;
}

static uint32_t mirrpane_get_height(void *data)
{
	struct mirrpane_source *s = data;
	LONG h = InterlockedCompareExchange(&s->height, 0, 0);
	return h > 0 ? (uint32_t)h : MP_FALLBACK_HEIGHT;
}

static enum gs_color_space mirrpane_get_color_space(void *data, size_t count, const enum gs_color_space *preferred_spaces)
{
	UNUSED_PARAMETER(data);
	UNUSED_PARAMETER(count);
	UNUSED_PARAMETER(preferred_spaces);
	return GS_CS_SRGB;
}

static void mirrpane_defaults(obs_data_t *settings)
{
	obs_data_set_default_bool(settings, "audio", true);
}

static void mirrpane_update(void *data, obs_data_t *settings)
{
	struct mirrpane_source *s = data;
	InterlockedExchange(&s->audio_enabled, obs_data_get_bool(settings, "audio") ? 1 : 0);
}

static obs_properties_t *mirrpane_properties(void *data)
{
	UNUSED_PARAMETER(data);
	obs_properties_t *props = obs_properties_create();
	obs_properties_add_bool(props, "audio", "輸出音訊（AirPlay／Android 聲音）");
	obs_properties_add_text(props, "hint",
				"請在背景執行鏡屏 MirrPane；開始鏡像後這個來源會自動顯示畫面與聲音。",
				OBS_TEXT_INFO);
	return props;
}

/* Called when the source is activated in a view: give the GPU path another
   chance in case the OBS device changed. */
static void mirrpane_activate(void *data)
{
	struct mirrpane_source *s = data;
	if (InterlockedExchange(&s->want_gpu, 1) == 0)
		mirrpane_store64(&s->gpu_failed_luid, 0);
}

/* Called when the source is hidden or deactivated: drop the opened shared
   textures so the receiver can free its GPU pool while nothing displays it.
   The callback can run off the graphics thread, hence the graphics lock. */
static void mirrpane_release_textures(void *data)
{
	struct mirrpane_source *s = data;
	obs_enter_graphics();
	flush_texture_cache(s);
	obs_leave_graphics();
}

/* Forwards the audio ring's PCM records to OBS. mirrpane_read_audio copies the
   PCM into the chunk buffers, so each chunk stays valid across the
   obs_source_output_audio calls that follow. */
static unsigned __stdcall mirrpane_audio_thread(void *arg)
{
	struct mirrpane_source *s = arg;
	struct mirrpane_audio_chunk chunks[8];
	uint64_t next_event_attempt_ns = 0;

	for (;;) {
		HANDLE waits[2] = {s->stop_event, s->wake_event};
		DWORD count = s->wake_event ? 2 : 1;
		DWORD waited = WaitForMultipleObjects(count, waits, FALSE, MP_AUDIO_WAIT_MS);
		if (waited == WAIT_OBJECT_0)
			break; /* stop_event */
		if (waited == WAIT_FAILED)
			break;

		uint64_t now = os_gettime_ns();
		if (!InterlockedCompareExchange(&s->audio_enabled, 0, 0))
			continue;
		if (!ensure_open(s, now))
			continue;
		if (!s->wake_event && now >= next_event_attempt_ns) {
			next_event_attempt_ns = now + MP_OPEN_RETRY_NS;
			s->wake_event = OpenEventW(SYNCHRONIZE, FALSE, MIRRPANE_OBS_EVENT);
		}

		for (;;) {
			size_t n = mirrpane_read_audio(&s->reader, chunks, 8);
			for (size_t i = 0; i < n; i++) {
				struct obs_source_audio audio;
				memset(&audio, 0, sizeof(audio));
				audio.data[0] = (const uint8_t *)chunks[i].pcm;
				audio.frames = chunks[i].frames;
				audio.speakers = SPEAKERS_STEREO;
				audio.format = AUDIO_FORMAT_16BIT;
				audio.samples_per_sec = MIRRPANE_AUDIO_RATE;
				audio.timestamp = chunks[i].timestamp_ns;
				obs_source_output_audio(s->source, &audio);
			}
			if (n < 8)
				break;
		}
	}
	return 0;
}

static void *mirrpane_create(obs_data_t *settings, obs_source_t *source)
{
	struct mirrpane_source *s = bzalloc(sizeof(*s));
	s->source = source;
	InitializeSRWLock(&s->lock);
	s->stop_event = CreateEventW(NULL, TRUE, FALSE, NULL);
	if (!s->stop_event) {
		bfree(s);
		return NULL;
	}
	InterlockedExchange(&s->want_gpu, 1);
	InterlockedExchange(&s->audio_enabled, obs_data_get_bool(settings, "audio") ? 1 : 0);
	s->thread = (HANDLE)_beginthreadex(NULL, 0, mirrpane_audio_thread, s, 0, NULL);
	if (!s->thread) {
		CloseHandle(s->stop_event);
		bfree(s);
		return NULL;
	}
	return s;
}

static void mirrpane_destroy(void *data)
{
	struct mirrpane_source *s = data;
	if (s->thread) {
		SetEvent(s->stop_event);
		WaitForSingleObject(s->thread, INFINITE);
		CloseHandle(s->thread);
	}
	if (s->stop_event)
		CloseHandle(s->stop_event);
	if (s->wake_event)
		CloseHandle(s->wake_event);
	if (s->producer_proc)
		CloseHandle(s->producer_proc);

	obs_enter_graphics();
	drop_picture(s);
	obs_leave_graphics();

	AcquireSRWLockExclusive(&s->lock);
	mirrpane_detach(&s->reader);
	mirrpane_close(&s->reader);
	ReleaseSRWLockExclusive(&s->lock);
	bfree(s);
}

struct obs_source_info mirrpane_source_info = {
	.id = MP_SOURCE_ID,
	.type = OBS_SOURCE_TYPE_INPUT,
	.output_flags = OBS_SOURCE_VIDEO | OBS_SOURCE_AUDIO | OBS_SOURCE_SRGB,
	.get_name = mirrpane_get_name,
	.create = mirrpane_create,
	.destroy = mirrpane_destroy,
	.get_width = mirrpane_get_width,
	.get_height = mirrpane_get_height,
	.get_defaults = mirrpane_defaults,
	.get_properties = mirrpane_properties,
	.update = mirrpane_update,
	.activate = mirrpane_activate,
	.deactivate = mirrpane_release_textures,
	.hide = mirrpane_release_textures,
	.video_render = mirrpane_render,
	.icon_type = OBS_ICON_TYPE_DESKTOP_CAPTURE,
	.video_get_color_space = mirrpane_get_color_space,
};

OBS_DECLARE_MODULE()

MODULE_EXPORT const char *obs_module_name(void)
{
	return "MirrPane OBS";
}

MODULE_EXPORT const char *obs_module_description(void)
{
	return "鏡屏 MirrPane 共享記憶體低延遲來源（畫面與聲音）";
}

bool obs_module_load(void)
{
	obs_register_source(&mirrpane_source_info);
	blog(LOG_INFO, "[MirrPane] plugin loaded (version %u)", (unsigned)obs_module_ver());
	return true;
}
