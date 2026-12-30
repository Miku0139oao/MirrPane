/*
 * MirrPane Virtual Camera — DirectShow video capture source filter.
 *
 * A self-contained in-process COM source filter (no DirectShow BaseClasses)
 * that exposes the MirrPane receiver's shared-memory pictures as a "鏡屏
 * MirrPane" video input device, so any DirectShow application (for example
 * 抖音直播伴侶, Zoom or a browser) can select it as its camera without OBS.
 *
 * The filter reads pictures the receiver publishes into shared memory. It
 * prefers the dedicated virtual-camera section (`Local\MirrPaneVCam`), where
 * the receiver writes the NV12 picture negotiated for this camera and the OBS
 * plugin keeps the OBS section to itself (including its GPU zero-copy path).
 * While no live receiver owns that section (an older receiver, or a section
 * left by one that exited) the filter falls back to the OBS section, where
 * older receivers published CPU RGBA and newer ones honour its request word
 * while the OBS plugin is not rendering. It attaches with its own words in
 * Reserved1[1..3] (see mirrpane_shm.h), never touching the OBS plugin's
 * Consumer* words. The filter watches the other section once per second and
 * moves to it when a live receiver appears there.
 *
 * DllRegisterServer registers for the current user under
 * HKCU\Software\Classes so regsvr32 needs no elevation. The MirrPane settings
 * page writes the same keys, preferring the machine-wide
 * HKLM\Software\Classes root through an administrator prompt so apps that do
 * not read the per-user root (for example 抖音直播伴侶) can enumerate the
 * camera too.
 */
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <dshow.h>
#include <dvdmedia.h>
#include <mmsystem.h>
#include <limits.h>
#include <malloc.h>
#include <process.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <new>
#include <vector>

#include "vircam_format.h"
#include "mirrpane_shm.h" /* obs-plugin/src, on the include path */

/* The request word carries the format as the vircam_format values. */
static_assert((int)VIRCAM_NV12 == (int)MIRRPANE_VCAM_FORMAT_NV12, "vircam NV12 format id");
static_assert((int)VIRCAM_YUY2 == (int)MIRRPANE_VCAM_FORMAT_YUY2, "vircam YUY2 format id");
static_assert((int)VIRCAM_RGB24 == (int)MIRRPANE_VCAM_FORMAT_RGB24, "vircam RGB24 format id");

/* Must match backend/cmd/mirrpane/vircam_windows.go and the keys
   DllRegisterServer writes. */
static const CLSID kVircamCLSID = {0x7c4e2b1a, 0x5d3f, 0x4a96, {0x9e, 0x2c, 0x1b, 0x8f, 0x6d, 0x3a, 0x4e, 0x57}};
static const wchar_t kFriendlyName[] = L"鏡屏 MirrPane";
static const wchar_t kPinName[] = L"Output";
static const wchar_t kClsidKey[] = L"CLSID\\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}";
static const wchar_t kCategoryKey[] =
	L"CLSID\\{860BB310-5D01-11d0-BD3B-00A0C911CE86}\\Instance\\{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}";

static HINSTANCE g_hinst = nullptr;
static volatile LONG g_cServerLocks = 0;
/* Filter instances in this process that currently hold the attach word of
   one section. Several apps (or several graphs in one app) may open the
   camera; a section's word is only cleared when the last instance attached to
   that section stops or migrates away, so one instance stopping (or moving
   from the OBS section to the dedicated one) never detaches the others. */
static volatile LONG g_vcamAttachLegacy = 0;
static volatile LONG g_vcamAttachDedicated = 0;

static void vcam_attach_count(bool onDedicated)
{
	InterlockedIncrement(onDedicated ? &g_vcamAttachDedicated : &g_vcamAttachLegacy);
}

static void vcam_detach_count(struct mirrpane_reader* r, bool onDedicated)
{
	LONG left = InterlockedDecrement(onDedicated ? &g_vcamAttachDedicated : &g_vcamAttachLegacy);
	if (left <= 0)
		mirrpane_vcam_detach(r);
}

/* ---------------------------------------------------------------------- */
/* Caps and media types                                                    */

struct VircamCaps {
	int width;
	int height;
	REFERENCE_TIME avg; /* 100 ns units */
	enum vircam_format format;
};

struct VircamFormat {
	int width;
	int height;
	REFERENCE_TIME avg;
	enum vircam_format format;
};

/* Best first: NV12 1080p30 is what apps pick when they take the first cap. */
static const VircamCaps kCaps[] = {
	{1920, 1080, 333333, VIRCAM_NV12},
	{1920, 1080, 166667, VIRCAM_NV12},
	{1280, 720, 333333, VIRCAM_NV12},
	{1280, 720, 166667, VIRCAM_NV12},
	{640, 480, 333333, VIRCAM_NV12},
	{640, 480, 166667, VIRCAM_NV12},
	{1920, 1080, 333333, VIRCAM_YUY2},
	{1920, 1080, 166667, VIRCAM_YUY2},
	{1280, 720, 333333, VIRCAM_YUY2},
	{1280, 720, 166667, VIRCAM_YUY2},
	{640, 480, 333333, VIRCAM_YUY2},
	{640, 480, 166667, VIRCAM_YUY2},
	{1920, 1080, 333333, VIRCAM_RGB24},
	{1920, 1080, 166667, VIRCAM_RGB24},
	{1280, 720, 333333, VIRCAM_RGB24},
	{1280, 720, 166667, VIRCAM_RGB24},
	{640, 480, 333333, VIRCAM_RGB24},
	{640, 480, 166667, VIRCAM_RGB24},
};
static const int kCapCount = (int)(sizeof(kCaps) / sizeof(kCaps[0]));

static const REFERENCE_TIME kMinFrameInterval = 166666; /* ~60 fps */
static const REFERENCE_TIME kMaxFrameInterval = 10000000; /* 1 fps */

static VircamFormat CapsFormat(int index)
{
	VircamFormat f;
	f.width = kCaps[index].width;
	f.height = kCaps[index].height;
	f.avg = kCaps[index].avg;
	f.format = kCaps[index].format;
	return f;
}

static bool SameFormat(const VircamFormat& a, const VircamFormat& b)
{
	return a.width == b.width && a.height == b.height && a.avg == b.avg && a.format == b.format;
}

static const GUID* FormatSubtype(enum vircam_format format)
{
	switch (format) {
	case VIRCAM_NV12:
		return &MEDIASUBTYPE_NV12;
	case VIRCAM_YUY2:
		return &MEDIASUBTYPE_YUY2;
	case VIRCAM_RGB24:
		return &MEDIASUBTYPE_RGB24;
	}
	return nullptr;
}

/* Fills pmt with a FORMAT_VideoInfo type whose pbFormat is allocated with
   CoTaskMemAlloc (free with FreeMediaType + CoTaskMemFree of the struct). */
static bool BuildMediaType(AM_MEDIA_TYPE* pmt, const VircamFormat& f)
{
	ZeroMemory(pmt, sizeof(*pmt));
	const GUID* sub = FormatSubtype(f.format);
	if (!sub)
		return false;
	pmt->majortype = MEDIATYPE_Video;
	pmt->subtype = *sub;
	pmt->bFixedSizeSamples = TRUE;
	pmt->bTemporalCompression = FALSE;
	pmt->lSampleSize = vircam_frame_bytes(f.width, f.height, f.format);
	pmt->formattype = FORMAT_VideoInfo;
	pmt->pUnk = nullptr;
	VIDEOINFOHEADER* vih = (VIDEOINFOHEADER*)CoTaskMemAlloc(sizeof(VIDEOINFOHEADER));
	if (!vih)
		return false;
	ZeroMemory(vih, sizeof(*vih));
	vih->AvgTimePerFrame = f.avg;
	vih->rcSource.left = 0;
	vih->rcSource.top = 0;
	vih->rcSource.right = f.width;
	vih->rcSource.bottom = f.height;
	vih->rcTarget = vih->rcSource;
	vih->bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
	vih->bmiHeader.biWidth = f.width;
	/* Positive for every format: RGB24 rows are bottom-up, NV12 and YUY2
	   rows are top-down as YUV capture filters conventionally write them. */
	vih->bmiHeader.biHeight = f.height;
	vih->bmiHeader.biPlanes = 1;
	switch (f.format) {
	case VIRCAM_NV12:
		vih->bmiHeader.biBitCount = 12;
		vih->bmiHeader.biCompression = MAKEFOURCC('N', 'V', '1', '2');
		break;
	case VIRCAM_YUY2:
		vih->bmiHeader.biBitCount = 16;
		vih->bmiHeader.biCompression = MAKEFOURCC('Y', 'U', 'Y', '2');
		break;
	default:
		vih->bmiHeader.biBitCount = 24;
		vih->bmiHeader.biCompression = BI_RGB;
		break;
	}
	vih->bmiHeader.biSizeImage = (DWORD)pmt->lSampleSize;
	pmt->pbFormat = (BYTE*)vih;
	pmt->cbFormat = sizeof(VIDEOINFOHEADER);
	return true;
}

static void FreeMediaTypeFields(AM_MEDIA_TYPE* pmt)
{
	if (!pmt)
		return;
	if (pmt->pbFormat) {
		CoTaskMemFree(pmt->pbFormat);
		pmt->pbFormat = nullptr;
	}
	if (pmt->pUnk) {
		pmt->pUnk->Release();
		pmt->pUnk = nullptr;
	}
	pmt->cbFormat = 0;
}

/* Deep-copies src (an AM_MEDIA_TYPE built by BuildMediaType) into dst. */
static bool CopyIntoMediaType(AM_MEDIA_TYPE* dst, const AM_MEDIA_TYPE* src)
{
	ZeroMemory(dst, sizeof(*dst));
	*dst = *src;
	dst->pUnk = nullptr;
	dst->pbFormat = nullptr;
	dst->cbFormat = 0;
	if (src->pbFormat && src->cbFormat > 0) {
		BYTE* buf = (BYTE*)CoTaskMemAlloc(src->cbFormat);
		if (!buf) {
			FreeMediaTypeFields(dst);
			return false;
		}
		memcpy(buf, src->pbFormat, src->cbFormat);
		dst->pbFormat = buf;
		dst->cbFormat = src->cbFormat;
	}
	return true;
}

/* Allocates a detached copy of src in *out. */
static HRESULT CloneMediaType(const AM_MEDIA_TYPE* src, AM_MEDIA_TYPE** out)
{
	if (!src || !out)
		return E_POINTER;
	AM_MEDIA_TYPE* m = (AM_MEDIA_TYPE*)CoTaskMemAlloc(sizeof(AM_MEDIA_TYPE));
	if (!m)
		return E_OUTOFMEMORY;
	if (!CopyIntoMediaType(m, src)) {
		CoTaskMemFree(m);
		return E_OUTOFMEMORY;
	}
	*out = m;
	return S_OK;
}

/* Frees a media type the sample owns (a CoTaskMemAlloc'd copy created by
   CloneOwnedMediaType). */
static void FreeOwnedMediaType(AM_MEDIA_TYPE* mt)
{
	if (!mt)
		return;
	if (mt->pbFormat)
		CoTaskMemFree(mt->pbFormat);
	if (mt->pUnk)
		mt->pUnk->Release();
	CoTaskMemFree(mt);
}

/* Allocates a self-contained copy of src for IMediaSample::SetMediaType; the
   caller frees it with FreeOwnedMediaType. */
static AM_MEDIA_TYPE* CloneOwnedMediaType(const AM_MEDIA_TYPE* src)
{
	if (!src)
		return nullptr;
	AM_MEDIA_TYPE* m = (AM_MEDIA_TYPE*)CoTaskMemAlloc(sizeof(AM_MEDIA_TYPE));
	if (!m)
		return nullptr;
	*m = *src;
	m->pbFormat = nullptr;
	m->cbFormat = 0;
	if (src->pUnk)
		src->pUnk->AddRef();
	if (src->pbFormat && src->cbFormat > 0) {
		m->pbFormat = (BYTE*)CoTaskMemAlloc(src->cbFormat);
		if (!m->pbFormat) {
			if (m->pUnk)
				m->pUnk->Release();
			CoTaskMemFree(m);
			return nullptr;
		}
		memcpy(m->pbFormat, src->pbFormat, src->cbFormat);
		m->cbFormat = src->cbFormat;
	}
	return m;
}

static bool ParseMediaType(const AM_MEDIA_TYPE* pmt, VircamFormat* out)
{
	if (!pmt || !out || !pmt->pbFormat)
		return false;
	if (!IsEqualGUID(pmt->majortype, MEDIATYPE_Video))
		return false;
	enum vircam_format fmt;
	if (IsEqualGUID(pmt->subtype, MEDIASUBTYPE_NV12))
		fmt = VIRCAM_NV12;
	else if (IsEqualGUID(pmt->subtype, MEDIASUBTYPE_YUY2))
		fmt = VIRCAM_YUY2;
	else if (IsEqualGUID(pmt->subtype, MEDIASUBTYPE_RGB24))
		fmt = VIRCAM_RGB24;
	else
		return false;

	const BITMAPINFOHEADER* bih = nullptr;
	REFERENCE_TIME avg = 0;
	if (IsEqualGUID(pmt->formattype, FORMAT_VideoInfo)) {
		if (pmt->cbFormat < sizeof(VIDEOINFOHEADER))
			return false;
		const VIDEOINFOHEADER* v = (const VIDEOINFOHEADER*)pmt->pbFormat;
		bih = &v->bmiHeader;
		avg = v->AvgTimePerFrame;
	} else if (IsEqualGUID(pmt->formattype, FORMAT_VideoInfo2)) {
		if (pmt->cbFormat < sizeof(VIDEOINFOHEADER2))
			return false;
		const VIDEOINFOHEADER2* v = (const VIDEOINFOHEADER2*)pmt->pbFormat;
		bih = &v->bmiHeader;
		avg = v->AvgTimePerFrame;
	} else {
		return false;
	}

	int w = bih->biWidth;
	int h = bih->biHeight < 0 ? -bih->biHeight : bih->biHeight;
	/* Even output dimensions so every chroma pair is complete; the caps list
	   three standard sizes, and custom even sizes up to 4K keep apps that
	   ask SetFormat for their own size working. */
	if (w < 2 || h < 2 || (w & 1) || (h & 1) || w > 4096 || h > 2304)
		return false;
	/* RGB24 is a DIB: BI_RGB rows are 4-byte aligned, so the tightly packed
	   RGB24 frames the filter produces match DirectShow's stride only when the
	   width is a multiple of 4. */
	if (fmt == VIRCAM_RGB24 && (w & 3))
		return false;
	if (avg < kMinFrameInterval || avg > kMaxFrameInterval)
		return false;

	out->width = w;
	out->height = h;
	out->avg = avg;
	out->format = fmt;
	return true;
}

/* ---------------------------------------------------------------------- */
/* Media sample and allocator                                              */

class VircamAllocator;

class VircamSample : public IMediaSample2 {
public:
	VircamSample(VircamAllocator* alloc, BYTE* buffer, LONG size);
	~VircamSample();

	/* IUnknown */
	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	/* IMediaSample */
	HRESULT STDMETHODCALLTYPE GetPointer(BYTE** ppBuffer) override;
	long STDMETHODCALLTYPE GetSize() override;
	HRESULT STDMETHODCALLTYPE GetTime(REFERENCE_TIME* pTimeStart, REFERENCE_TIME* pTimeEnd) override;
	HRESULT STDMETHODCALLTYPE SetTime(REFERENCE_TIME* pTimeStart, REFERENCE_TIME* pTimeEnd) override;
	HRESULT STDMETHODCALLTYPE IsSyncPoint() override;
	HRESULT STDMETHODCALLTYPE SetSyncPoint(BOOL bIsSyncPoint) override;
	HRESULT STDMETHODCALLTYPE IsPreroll() override;
	HRESULT STDMETHODCALLTYPE SetPreroll(BOOL bIsPreroll) override;
	long STDMETHODCALLTYPE GetActualDataLength() override;
	HRESULT STDMETHODCALLTYPE SetActualDataLength(long len) override;
	HRESULT STDMETHODCALLTYPE GetMediaType(AM_MEDIA_TYPE** ppMediaType) override;
	HRESULT STDMETHODCALLTYPE SetMediaType(AM_MEDIA_TYPE* pMediaType) override;
	HRESULT STDMETHODCALLTYPE IsDiscontinuity() override;
	HRESULT STDMETHODCALLTYPE SetDiscontinuity(BOOL bDiscontinuity) override;
	HRESULT STDMETHODCALLTYPE GetMediaTime(LONGLONG* pTimeStart, LONGLONG* pTimeEnd) override;
	HRESULT STDMETHODCALLTYPE SetMediaTime(LONGLONG* pTimeStart, LONGLONG* pTimeEnd) override;

	/* IMediaSample2 */
	HRESULT STDMETHODCALLTYPE GetProperties(DWORD cbProperties, BYTE* pbProperties) override;
	HRESULT STDMETHODCALLTYPE SetProperties(DWORD cbProperties, const BYTE* pbProperties) override;

	void ResetForReuse();

private:
	friend class VircamAllocator;
	LONG m_ref;
	VircamAllocator* m_alloc;
	BYTE* m_buffer;
	AM_SAMPLE2_PROPERTIES m_props;
	LONGLONG m_mediaStart;
	LONGLONG m_mediaEnd;
};

class VircamAllocator : public IMemAllocator {
public:
	VircamAllocator();
	~VircamAllocator();

	/* IUnknown */
	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	/* IMemAllocator */
	HRESULT STDMETHODCALLTYPE SetProperties(ALLOCATOR_PROPERTIES* pRequest, ALLOCATOR_PROPERTIES* pActual) override;
	HRESULT STDMETHODCALLTYPE GetProperties(ALLOCATOR_PROPERTIES* pProps) override;
	HRESULT STDMETHODCALLTYPE Commit() override;
	HRESULT STDMETHODCALLTYPE Decommit() override;
	HRESULT STDMETHODCALLTYPE GetBuffer(IMediaSample** ppBuffer, REFERENCE_TIME* pStartTime,
	                                    REFERENCE_TIME* pEndTime, DWORD dwFlags) override;
	HRESULT STDMETHODCALLTYPE ReleaseBuffer(IMediaSample* pBuffer) override;

	void ReturnSample(VircamSample* sample);

private:
	LONG m_ref;
	SRWLOCK m_lock;
	CONDITION_VARIABLE m_cv;
	ALLOCATOR_PROPERTIES m_props;
	bool m_committed;
	std::vector<VircamSample*> m_free;
};

/* --- VircamSample --- */

VircamSample::VircamSample(VircamAllocator* alloc, BYTE* buffer, LONG size)
	: m_ref(1), m_alloc(alloc), m_buffer(buffer), m_mediaStart(0), m_mediaEnd(0)
{
	m_alloc->AddRef();
	ZeroMemory(&m_props, sizeof(m_props));
	m_props.cbData = sizeof(AM_SAMPLE2_PROPERTIES);
	m_props.pbBuffer = m_buffer;
	m_props.cbBuffer = size;
}

VircamSample::~VircamSample()
{
	FreeOwnedMediaType(m_props.pMediaType);
	m_props.pMediaType = nullptr;
	if (m_buffer) {
		_aligned_free(m_buffer);
		m_buffer = nullptr;
	}
	if (m_alloc) {
		m_alloc->Release();
		m_alloc = nullptr;
	}
}

void VircamSample::ResetForReuse()
{
	FreeOwnedMediaType(m_props.pMediaType);
	m_props.dwSampleFlags = 0;
	m_props.dwTypeSpecificFlags = 0;
	m_props.lActual = 0;
	m_props.tStart = 0;
	m_props.tStop = 0;
	m_props.dwStreamId = 0;
	m_props.pMediaType = nullptr;
	m_mediaStart = 0;
	m_mediaEnd = 0;
}

HRESULT STDMETHODCALLTYPE VircamSample::QueryInterface(REFIID riid, void** ppv)
{
	if (!ppv)
		return E_POINTER;
	if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IMediaSample)) ||
	    IsEqualIID(riid, __uuidof(IMediaSample2))) {
		*ppv = static_cast<IMediaSample2*>(this);
		AddRef();
		return S_OK;
	}
	*ppv = nullptr;
	return E_NOINTERFACE;
}

ULONG STDMETHODCALLTYPE VircamSample::AddRef()
{
	return (ULONG)InterlockedIncrement(&m_ref);
}

ULONG STDMETHODCALLTYPE VircamSample::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0 && m_alloc) {
		m_alloc->ReturnSample(this);
		return 0;
	}
	return (ULONG)n;
}

HRESULT STDMETHODCALLTYPE VircamSample::GetPointer(BYTE** ppBuffer)
{
	if (!ppBuffer)
		return E_POINTER;
	*ppBuffer = m_buffer;
	return S_OK;
}

long STDMETHODCALLTYPE VircamSample::GetSize()
{
	return m_props.cbBuffer;
}

HRESULT STDMETHODCALLTYPE VircamSample::GetTime(REFERENCE_TIME* pTimeStart, REFERENCE_TIME* pTimeEnd)
{
	if (pTimeStart)
		*pTimeStart = m_props.tStart;
	if (pTimeEnd)
		*pTimeEnd = m_props.tStop;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetTime(REFERENCE_TIME* pTimeStart, REFERENCE_TIME* pTimeEnd)
{
	if (pTimeStart)
		m_props.tStart = *pTimeStart;
	if (pTimeEnd)
		m_props.tStop = *pTimeEnd;
	if (pTimeStart && pTimeEnd)
		m_props.dwSampleFlags |= AM_SAMPLE_TIMEVALID;
	else
		m_props.dwSampleFlags &= ~(DWORD)AM_SAMPLE_TIMEVALID;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::IsSyncPoint()
{
	return (m_props.dwSampleFlags & AM_SAMPLE_SPLICEPOINT) ? S_OK : S_FALSE;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetSyncPoint(BOOL bIsSyncPoint)
{
	if (bIsSyncPoint)
		m_props.dwSampleFlags |= AM_SAMPLE_SPLICEPOINT;
	else
		m_props.dwSampleFlags &= ~(DWORD)AM_SAMPLE_SPLICEPOINT;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::IsPreroll()
{
	return (m_props.dwSampleFlags & AM_SAMPLE_PREROLL) ? S_OK : S_FALSE;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetPreroll(BOOL bIsPreroll)
{
	if (bIsPreroll)
		m_props.dwSampleFlags |= AM_SAMPLE_PREROLL;
	else
		m_props.dwSampleFlags &= ~(DWORD)AM_SAMPLE_PREROLL;
	return S_OK;
}

long STDMETHODCALLTYPE VircamSample::GetActualDataLength()
{
	return m_props.lActual;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetActualDataLength(long len)
{
	if (len < 0 || len > m_props.cbBuffer)
		return E_INVALIDARG;
	m_props.lActual = len;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::GetMediaType(AM_MEDIA_TYPE** ppMediaType)
{
	if (!ppMediaType)
		return E_POINTER;
	*ppMediaType = nullptr;
	if (!m_props.pMediaType)
		return S_FALSE; /* no media type on this sample */
	/* The caller frees the returned copy with DeleteMediaType. */
	AM_MEDIA_TYPE* copy = CloneOwnedMediaType(m_props.pMediaType);
	if (!copy)
		return E_OUTOFMEMORY;
	*ppMediaType = copy;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetMediaType(AM_MEDIA_TYPE* pMediaType)
{
	/* Keep a private copy: the caller may free its type right after this call. */
	AM_MEDIA_TYPE* copy = nullptr;
	if (pMediaType) {
		copy = CloneOwnedMediaType(pMediaType);
		if (!copy)
			return E_OUTOFMEMORY;
	}
	FreeOwnedMediaType(m_props.pMediaType);
	m_props.pMediaType = copy;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::IsDiscontinuity()
{
	return (m_props.dwSampleFlags & AM_SAMPLE_DATADISCONTINUITY) ? S_OK : S_FALSE;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetDiscontinuity(BOOL bDiscontinuity)
{
	if (bDiscontinuity)
		m_props.dwSampleFlags |= AM_SAMPLE_DATADISCONTINUITY;
	else
		m_props.dwSampleFlags &= ~(DWORD)AM_SAMPLE_DATADISCONTINUITY;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::GetMediaTime(LONGLONG* pTimeStart, LONGLONG* pTimeEnd)
{
	if (pTimeStart)
		*pTimeStart = m_mediaStart;
	if (pTimeEnd)
		*pTimeEnd = m_mediaEnd;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetMediaTime(LONGLONG* pTimeStart, LONGLONG* pTimeEnd)
{
	if (pTimeStart)
		m_mediaStart = *pTimeStart;
	if (pTimeEnd)
		m_mediaEnd = *pTimeEnd;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::GetProperties(DWORD cbProperties, BYTE* pbProperties)
{
	if (!pbProperties && cbProperties > 0)
		return E_POINTER;
	DWORD n = cbProperties > sizeof(m_props) ? (DWORD)sizeof(m_props) : cbProperties;
	if (n > 0)
		memcpy(pbProperties, &m_props, n);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamSample::SetProperties(DWORD cbProperties, const BYTE* pbProperties)
{
	if (!pbProperties && cbProperties > 0)
		return E_POINTER;
	if (cbProperties == 0)
		return S_OK;
	AM_SAMPLE2_PROPERTIES props = m_props;
	DWORD n = cbProperties > sizeof(props) ? (DWORD)sizeof(props) : cbProperties;
	memcpy(&props, pbProperties, n);
	if (props.lActual < 0 || props.lActual > m_props.cbBuffer)
		return E_INVALIDARG;
	if (cbProperties >= offsetof(AM_SAMPLE2_PROPERTIES, pMediaType) + sizeof(AM_MEDIA_TYPE*) &&
	    (props.dwSampleFlags & AM_SAMPLE_TYPECHANGED)) {
		HRESULT hr = SetMediaType(props.pMediaType);
		if (FAILED(hr))
			return hr;
	}
	m_props.dwTypeSpecificFlags = props.dwTypeSpecificFlags;
	m_props.dwSampleFlags = props.dwSampleFlags;
	m_props.lActual = props.lActual;
	m_props.tStart = props.tStart;
	m_props.tStop = props.tStop;
	m_props.dwStreamId = props.dwStreamId;
	m_props.cbData = sizeof(AM_SAMPLE2_PROPERTIES);
	return S_OK;
}

/* --- VircamAllocator --- */

VircamAllocator::VircamAllocator() : m_ref(1), m_committed(false)
{
	InitializeSRWLock(&m_lock);
	InitializeConditionVariable(&m_cv);
	ZeroMemory(&m_props, sizeof(m_props));
}

VircamAllocator::~VircamAllocator()
{
	std::vector<VircamSample*> remaining;
	remaining.swap(m_free);
	for (VircamSample* s : remaining)
		delete s;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::QueryInterface(REFIID riid, void** ppv)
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

ULONG STDMETHODCALLTYPE VircamAllocator::AddRef()
{
	return (ULONG)InterlockedIncrement(&m_ref);
}

ULONG STDMETHODCALLTYPE VircamAllocator::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0)
		delete this;
	return (ULONG)n;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::SetProperties(ALLOCATOR_PROPERTIES* pRequest,
                                                         ALLOCATOR_PROPERTIES* pActual)
{
	if (!pRequest)
		return E_POINTER;
	if (pRequest->cBuffers < 1 || pRequest->cbBuffer <= 0)
		return E_INVALIDARG;
	AcquireSRWLockExclusive(&m_lock);
	if (m_committed) {
		ReleaseSRWLockExclusive(&m_lock);
		return VFW_E_ALREADY_COMMITTED;
	}
	m_props.cBuffers = pRequest->cBuffers;
	m_props.cbBuffer = pRequest->cbBuffer;
	LONG align = pRequest->cbAlign > 0 ? pRequest->cbAlign : 1;
	if (align > 16 && (align & (align - 1)) != 0)
		align = 16;
	m_props.cbAlign = align;
	m_props.cbPrefix = 0;
	if (pActual)
		*pActual = m_props;
	ReleaseSRWLockExclusive(&m_lock);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::GetProperties(ALLOCATOR_PROPERTIES* pProps)
{
	if (!pProps)
		return E_POINTER;
	AcquireSRWLockExclusive(&m_lock);
	*pProps = m_props;
	ReleaseSRWLockExclusive(&m_lock);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::Commit()
{
	AcquireSRWLockExclusive(&m_lock);
	if (m_committed) {
		ReleaseSRWLockExclusive(&m_lock);
		return S_OK;
	}
	ALLOCATOR_PROPERTIES props = m_props;
	ReleaseSRWLockExclusive(&m_lock);
	if (props.cBuffers < 1 || props.cbBuffer <= 0)
		return E_INVALIDARG;

	AddRef();
	std::vector<VircamSample*> made;
	size_t align = props.cbAlign > 16 ? (size_t)props.cbAlign : 16;
	for (LONG i = 0; i < props.cBuffers; i++) {
		BYTE* buf = (BYTE*)_aligned_malloc((size_t)props.cbBuffer, align);
		if (!buf)
			break;
		VircamSample* s = new (std::nothrow) VircamSample(this, buf, props.cbBuffer);
		if (!s) {
			_aligned_free(buf);
			break;
		}
		made.push_back(s);
	}
	if ((LONG)made.size() != props.cBuffers) {
		for (VircamSample* s : made)
			s->Release(); /* uncommitted: ReturnSample deletes it */
		Release();
		return E_OUTOFMEMORY;
	}

	AcquireSRWLockExclusive(&m_lock);
	m_committed = true;
	for (VircamSample* s : made)
		m_free.push_back(s);
	ReleaseSRWLockExclusive(&m_lock);
	WakeAllConditionVariable(&m_cv);
	Release();
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::Decommit()
{
	AddRef();
	std::vector<VircamSample*> toFree;
	AcquireSRWLockExclusive(&m_lock);
	m_committed = false;
	toFree.swap(m_free);
	ReleaseSRWLockExclusive(&m_lock);
	WakeAllConditionVariable(&m_cv);
	for (VircamSample* s : toFree)
		s->Release(); /* uncommitted: ReturnSample deletes it */
	Release();
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamAllocator::GetBuffer(IMediaSample** ppBuffer, REFERENCE_TIME* pStartTime,
                                                     REFERENCE_TIME* pEndTime, DWORD dwFlags)
{
	(void)pStartTime;
	(void)pEndTime;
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
			VircamSample* s = m_free.back();
			m_free.pop_back();
			ReleaseSRWLockExclusive(&m_lock);
			s->ResetForReuse();
			*ppBuffer = s; /* the free list's reference now belongs to the caller */
			Release();
			return S_OK;
		}
		/* dwFlags is a bitmask of standard AM_GBF_* flags: return at once
		   only when AM_GBF_NOWAIT is set; otherwise wait until a sample is
		   returned or the allocator is decommitted. */
		if (dwFlags & AM_GBF_NOWAIT) {
			ReleaseSRWLockExclusive(&m_lock);
			Release();
			return VFW_E_TIMEOUT;
		}
		SleepConditionVariableSRW(&m_cv, &m_lock, INFINITE, 0);
	}
}

HRESULT STDMETHODCALLTYPE VircamAllocator::ReleaseBuffer(IMediaSample* pBuffer)
{
	if (!pBuffer)
		return E_POINTER;
	pBuffer->Release();
	return S_OK;
}

void VircamAllocator::ReturnSample(VircamSample* sample)
{
	if (!sample)
		return;
	AddRef();
	AcquireSRWLockExclusive(&m_lock);
	if (m_committed && sample->m_props.cbBuffer == m_props.cbBuffer) {
		/* Resurrect the zeroed refcount as the free list's reference. */
		sample->m_ref = 1;
		m_free.push_back(sample);
		ReleaseSRWLockExclusive(&m_lock);
		WakeConditionVariable(&m_cv);
		Release();
		return;
	}
	/* Uncommitted, or a stale sample from a smaller format the allocator had
	   before a re-negotiation: never hand it out for the current buffer size. */
	ReleaseSRWLockExclusive(&m_lock);
	delete sample; /* frees its buffer and releases the allocator */
	Release();
}

/* ---------------------------------------------------------------------- */
/* Enumeration objects                                                     */

class VircamFilter;

class VircamEnumPins : public IEnumPins {
public:
	explicit VircamEnumPins(VircamFilter* filter);
	~VircamEnumPins();

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	HRESULT STDMETHODCALLTYPE Next(ULONG cPins, IPin** ppPins, ULONG* pcFetched) override;
	HRESULT STDMETHODCALLTYPE Skip(ULONG cPins) override;
	HRESULT STDMETHODCALLTYPE Reset() override;
	HRESULT STDMETHODCALLTYPE Clone(IEnumPins** ppEnum) override;

private:
	LONG m_ref;
	VircamFilter* m_filter;
	ULONG m_pos;
};

class VircamEnumMediaTypes : public IEnumMediaTypes {
public:
	explicit VircamEnumMediaTypes(ULONG pos);
	~VircamEnumMediaTypes() {}

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	HRESULT STDMETHODCALLTYPE Next(ULONG cMediaTypes, AM_MEDIA_TYPE** ppMediaTypes, ULONG* pcFetched) override;
	HRESULT STDMETHODCALLTYPE Skip(ULONG cMediaTypes) override;
	HRESULT STDMETHODCALLTYPE Reset() override;
	HRESULT STDMETHODCALLTYPE Clone(IEnumMediaTypes** ppEnum) override;

private:
	LONG m_ref;
	ULONG m_pos;
};

/* ---------------------------------------------------------------------- */
/* Pin                                                                     */

class VircamFilter;

class VircamPin : public IPin, public IAMStreamConfig, public IKsPropertySet {
public:
	explicit VircamPin(VircamFilter* filter);
	~VircamPin();

	/* IUnknown */
	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	/* IPin */
	HRESULT STDMETHODCALLTYPE Connect(IPin* pReceivePin, const AM_MEDIA_TYPE* pmt) override;
	HRESULT STDMETHODCALLTYPE ReceiveConnection(IPin* pConnector, const AM_MEDIA_TYPE* pmt) override;
	HRESULT STDMETHODCALLTYPE Disconnect() override;
	HRESULT STDMETHODCALLTYPE ConnectedTo(IPin** pPin) override;
	HRESULT STDMETHODCALLTYPE ConnectionMediaType(AM_MEDIA_TYPE* pmt) override;
	HRESULT STDMETHODCALLTYPE QueryPinInfo(PIN_INFO* pInfo) override;
	HRESULT STDMETHODCALLTYPE QueryDirection(PIN_DIRECTION* pPinDir) override;
	HRESULT STDMETHODCALLTYPE QueryId(LPWSTR* Id) override;
	HRESULT STDMETHODCALLTYPE QueryAccept(const AM_MEDIA_TYPE* pmt) override;
	HRESULT STDMETHODCALLTYPE EnumMediaTypes(IEnumMediaTypes** ppEnum) override;
	HRESULT STDMETHODCALLTYPE QueryInternalConnections(IPin** apPin, ULONG* nPin) override;
	HRESULT STDMETHODCALLTYPE EndOfStream() override;
	HRESULT STDMETHODCALLTYPE BeginFlush() override;
	HRESULT STDMETHODCALLTYPE EndFlush() override;
	HRESULT STDMETHODCALLTYPE NewSegment(REFERENCE_TIME tStart, REFERENCE_TIME tStop, double dRate) override;

	/* IAMStreamConfig */
	HRESULT STDMETHODCALLTYPE SetFormat(AM_MEDIA_TYPE* pmt) override;
	HRESULT STDMETHODCALLTYPE GetFormat(AM_MEDIA_TYPE** ppmt) override;
	HRESULT STDMETHODCALLTYPE GetNumberOfCapabilities(int* piCount, int* piSize) override;
	HRESULT STDMETHODCALLTYPE GetStreamCaps(int iIndex, AM_MEDIA_TYPE** ppmt, BYTE* pSCC) override;

	/* IKsPropertySet: the pin category tells capture apps this is a capture pin
	   (ffmpeg's dshow input and most capture graphs query it before using a pin). */
	HRESULT STDMETHODCALLTYPE Set(REFGUID guidPropSet, DWORD dwPropID, LPVOID pInstanceData,
	                              DWORD cbInstanceData, LPVOID pPropData, DWORD cbPropData) override;
	HRESULT STDMETHODCALLTYPE Get(REFGUID guidPropSet, DWORD dwPropID, LPVOID pInstanceData,
	                              DWORD cbInstanceData, LPVOID pPropData, DWORD cbPropData,
	                              DWORD* pcbReturned) override;
	HRESULT STDMETHODCALLTYPE QuerySupported(REFGUID guidPropSet, DWORD dwPropID,
	                                         DWORD* pTypeSupport) override;

	bool IsConnected() const
	{
		EnterCriticalSection(&m_cs);
		bool connected = m_connected;
		LeaveCriticalSection(&m_cs);
		return connected;
	}

private:
	HRESULT TryConnect(IPin* pReceivePin, const VircamFormat& f);

	mutable CRITICAL_SECTION m_cs;
	VircamFilter* m_filter; /* owns this pin; AddRef/Release delegate to m_filter */
	bool m_connected;
	IPin* m_peer;
	AM_MEDIA_TYPE m_mt;
	VircamFormat m_format;
	bool m_hasPreferred;
	VircamFormat m_preferred;
};

/* ---------------------------------------------------------------------- */
/* Filter                                                                  */

class VircamFilter : public IBaseFilter {
public:
	VircamFilter();
	~VircamFilter();

	/* IUnknown */
	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override;
	ULONG STDMETHODCALLTYPE AddRef() override;
	ULONG STDMETHODCALLTYPE Release() override;

	/* IPersist */
	HRESULT STDMETHODCALLTYPE GetClassID(CLSID* pClassID) override;

	/* IMediaFilter */
	HRESULT STDMETHODCALLTYPE Stop() override;
	HRESULT STDMETHODCALLTYPE Pause() override;
	HRESULT STDMETHODCALLTYPE Run(REFERENCE_TIME tStart) override;
	HRESULT STDMETHODCALLTYPE GetState(DWORD dwMilliSecsTimeout, FILTER_STATE* State) override;
	HRESULT STDMETHODCALLTYPE SetSyncSource(IReferenceClock* pClock) override;
	HRESULT STDMETHODCALLTYPE GetSyncSource(IReferenceClock** pClock) override;

	/* IBaseFilter */
	HRESULT STDMETHODCALLTYPE EnumPins(IEnumPins** ppEnum) override;
	HRESULT STDMETHODCALLTYPE FindPin(LPCWSTR Id, IPin** ppPin) override;
	HRESULT STDMETHODCALLTYPE QueryFilterInfo(FILTER_INFO* pInfo) override;
	HRESULT STDMETHODCALLTYPE JoinFilterGraph(IFilterGraph* pGraph, LPCWSTR pName) override;
	HRESULT STDMETHODCALLTYPE QueryVendorInfo(LPWSTR* pVendorInfo) override;

	/* Internal */
	VircamPin* Pin() { return m_pin; }
	FILTER_STATE State();
	HRESULT CompleteConnect(IPin* peerPin, const VircamFormat& f);
	void BreakConnect();

private:
	static unsigned __stdcall ThreadEntry(void* arg);
	void Worker();
	HRESULT EnsureWorker();
	REFERENCE_TIME NowRef();
	bool EnsureReaderOpen();
	void MaybeSwitchSection();
	void UpdateFrame();
	HRESULT DeliverFrame(bool preroll, REFERENCE_TIME start, REFERENCE_TIME end);

	LONG m_ref;
	CRITICAL_SECTION m_cs;
	CRITICAL_SECTION m_stateCs;
	FILTER_STATE m_state;
	LONG m_stopRequested;
	LONG m_runEpoch;
	REFERENCE_TIME m_runStart;
	REFERENCE_TIME m_realStart;
	HANDLE m_wake;
	HANDLE m_thread;
	IReferenceClock* m_clock;
	IFilterGraph* m_graph;
	WCHAR m_name[128];

	/* Connection; set in CompleteConnect and cleared in BreakConnect. */
	VircamPin* m_pin;
	IMemInputPin* m_input;
	IPin* m_peerPin; /* the downstream pin itself, for NewSegment and flushes */
	IMemAllocator* m_alloc;
	bool m_ownAlloc; /* m_alloc is the VircamAllocator this filter created */
	VircamFormat m_format;
	int m_frameBytes;
	int m_outW;
	int m_outH;
	enum vircam_format m_outFmt;

	/* Streaming reader and frame cache; owned by the worker thread.
	   m_readerOnDedicated tells which section m_reader maps: the dedicated
	   virtual-camera section or the fallback OBS section. */
	struct mirrpane_reader m_reader;
	bool m_readerOpen;
	bool m_readerOnDedicated;
	ULONGLONG m_lastSwitchTry;
	bool m_attached;
	uint64_t m_attachedGen;
	bool m_aliveChecked;
	bool m_producerAlive;
	ULONGLONG m_lastOpenTry;
	ULONGLONG m_lastAliveCheck;
	uint8_t* m_frame;
	uint64_t m_frameSeq;
	int m_frameFmt;
	bool m_haveFrame;
	/* Scratch RGBA copy used only when an NV12 slot's size differs from the
	   negotiated output (a second camera instance with another format). */
	uint8_t* m_nv12RGBA;
	size_t m_nv12RGBACap;
	LONGLONG m_qpcFreq;
};

/* ---------------------------------------------------------------------- */
/* VircamEnumPins                                                          */

VircamEnumPins::VircamEnumPins(VircamFilter* filter) : m_ref(1), m_filter(filter), m_pos(0)
{
	if (m_filter)
		m_filter->AddRef();
}

VircamEnumPins::~VircamEnumPins()
{
	if (m_filter)
		m_filter->Release();
}

HRESULT STDMETHODCALLTYPE VircamEnumPins::QueryInterface(REFIID riid, void** ppv)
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

ULONG STDMETHODCALLTYPE VircamEnumPins::AddRef() { return (ULONG)InterlockedIncrement(&m_ref); }

ULONG STDMETHODCALLTYPE VircamEnumPins::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0) {
		delete this;
		return 0;
	}
	return (ULONG)n;
}

HRESULT STDMETHODCALLTYPE VircamEnumPins::Next(ULONG cPins, IPin** ppPins, ULONG* pcFetched)
{
	if (!ppPins)
		return E_POINTER;
	if (cPins != 1 && !pcFetched)
		return E_POINTER;
	ULONG fetched = 0;
	while (fetched < cPins && m_pos == 0 && m_filter && m_filter->Pin()) {
		IPin* pin = nullptr;
		HRESULT hr = m_filter->Pin()->QueryInterface(__uuidof(IPin), (void**)&pin);
		if (FAILED(hr)) {
			if (pcFetched)
				*pcFetched = fetched;
			return hr;
		}
		ppPins[fetched++] = pin;
		m_pos++;
	}
	if (pcFetched)
		*pcFetched = fetched;
	return fetched == cPins ? S_OK : S_FALSE;
}

HRESULT STDMETHODCALLTYPE VircamEnumPins::Skip(ULONG cPins)
{
	/* S_OK only when every requested item was skipped; the single pin is the
	   whole collection. */
	uint64_t want = (uint64_t)m_pos + (uint64_t)cPins;
	if (want > 1) {
		m_pos = 1;
		return S_FALSE;
	}
	m_pos = (ULONG)want;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamEnumPins::Reset()
{
	m_pos = 0;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamEnumPins::Clone(IEnumPins** ppEnum)
{
	if (!ppEnum)
		return E_POINTER;
	VircamEnumPins* e = new (std::nothrow) VircamEnumPins(m_filter);
	if (!e)
		return E_OUTOFMEMORY;
	e->m_pos = m_pos;
	*ppEnum = e;
	return S_OK;
}

/* ---------------------------------------------------------------------- */
/* VircamEnumMediaTypes                                                    */

VircamEnumMediaTypes::VircamEnumMediaTypes(ULONG pos) : m_ref(1), m_pos(pos) {}

HRESULT STDMETHODCALLTYPE VircamEnumMediaTypes::QueryInterface(REFIID riid, void** ppv)
{
	if (!ppv)
		return E_POINTER;
	if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IEnumMediaTypes))) {
		*ppv = static_cast<IEnumMediaTypes*>(this);
		AddRef();
		return S_OK;
	}
	*ppv = nullptr;
	return E_NOINTERFACE;
}

ULONG STDMETHODCALLTYPE VircamEnumMediaTypes::AddRef() { return (ULONG)InterlockedIncrement(&m_ref); }

ULONG STDMETHODCALLTYPE VircamEnumMediaTypes::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0) {
		delete this;
		return 0;
	}
	return (ULONG)n;
}

HRESULT STDMETHODCALLTYPE VircamEnumMediaTypes::Next(ULONG cMediaTypes, AM_MEDIA_TYPE** ppMediaTypes,
                                                     ULONG* pcFetched)
{
	if (!ppMediaTypes)
		return E_POINTER;
	if (cMediaTypes != 1 && !pcFetched)
		return E_POINTER;
	ULONG fetched = 0;
	while (fetched < cMediaTypes && m_pos < (ULONG)kCapCount) {
		AM_MEDIA_TYPE* mt = (AM_MEDIA_TYPE*)CoTaskMemAlloc(sizeof(AM_MEDIA_TYPE));
		if (!mt) {
			if (pcFetched)
				*pcFetched = fetched;
			return E_OUTOFMEMORY;
		}
		if (!BuildMediaType(mt, CapsFormat((int)m_pos))) {
			CoTaskMemFree(mt);
			if (pcFetched)
				*pcFetched = fetched;
			return E_OUTOFMEMORY;
		}
		ppMediaTypes[fetched++] = mt;
		m_pos++;
	}
	if (pcFetched)
		*pcFetched = fetched;
	return fetched == cMediaTypes ? S_OK : S_FALSE;
}

HRESULT STDMETHODCALLTYPE VircamEnumMediaTypes::Skip(ULONG cMediaTypes)
{
	/* S_OK only when every requested item was skipped (landing exactly on the
	   end counts); asking past the end skips the rest and returns S_FALSE. */
	uint64_t want = (uint64_t)m_pos + (uint64_t)cMediaTypes;
	if (want > (uint64_t)kCapCount) {
		m_pos = (ULONG)kCapCount;
		return S_FALSE;
	}
	m_pos = (ULONG)want;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamEnumMediaTypes::Reset()
{
	m_pos = 0;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamEnumMediaTypes::Clone(IEnumMediaTypes** ppEnum)
{
	if (!ppEnum)
		return E_POINTER;
	VircamEnumMediaTypes* e = new (std::nothrow) VircamEnumMediaTypes(m_pos);
	if (!e)
		return E_OUTOFMEMORY;
	*ppEnum = e;
	return S_OK;
}

/* ---------------------------------------------------------------------- */
/* VircamPin                                                               */

VircamPin::VircamPin(VircamFilter* filter)
	: m_filter(filter), m_connected(false), m_peer(nullptr), m_hasPreferred(false)
{
	InitializeCriticalSection(&m_cs);
	ZeroMemory(&m_mt, sizeof(m_mt));
	ZeroMemory(&m_format, sizeof(m_format));
	ZeroMemory(&m_preferred, sizeof(m_preferred));
}

VircamPin::~VircamPin()
{
	FreeMediaTypeFields(&m_mt);
	if (m_peer) {
		m_peer->Release();
		m_peer = nullptr;
	}
	DeleteCriticalSection(&m_cs);
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryInterface(REFIID riid, void** ppv)
{
	if (!ppv)
		return E_POINTER;
	if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IPin))) {
		*ppv = static_cast<IPin*>(this);
		AddRef();
		return S_OK;
	}
	if (IsEqualIID(riid, __uuidof(IAMStreamConfig))) {
		*ppv = static_cast<IAMStreamConfig*>(this);
		AddRef();
		return S_OK;
	}
	if (IsEqualIID(riid, __uuidof(IKsPropertySet))) {
		*ppv = static_cast<IKsPropertySet*>(this);
		AddRef();
		return S_OK;
	}
	*ppv = nullptr;
	return E_NOINTERFACE;
}

ULONG STDMETHODCALLTYPE VircamPin::AddRef() { return m_filter->AddRef(); }

ULONG STDMETHODCALLTYPE VircamPin::Release() { return m_filter->Release(); }

HRESULT VircamPin::TryConnect(IPin* pReceivePin, const VircamFormat& f)
{
	AM_MEDIA_TYPE mt;
	if (!BuildMediaType(&mt, f))
		return E_OUTOFMEMORY;
	HRESULT hr = pReceivePin->ReceiveConnection(this, &mt);
	if (SUCCEEDED(hr)) {
		hr = m_filter->CompleteConnect(pReceivePin, f);
		if (SUCCEEDED(hr)) {
			if (CopyIntoMediaType(&m_mt, &mt)) {
				m_peer = pReceivePin;
				m_peer->AddRef();
				m_format = f;
				m_connected = true;
			} else {
				m_filter->BreakConnect();
				pReceivePin->Disconnect();
				hr = E_OUTOFMEMORY;
			}
		} else {
			pReceivePin->Disconnect();
		}
	}
	FreeMediaTypeFields(&mt);
	return hr;
}

HRESULT STDMETHODCALLTYPE VircamPin::Connect(IPin* pReceivePin, const AM_MEDIA_TYPE* pmt)
{
	if (!pReceivePin)
		return E_POINTER;
	EnterCriticalSection(&m_cs);
	if (m_connected) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_ALREADY_CONNECTED;
	}
	if (m_filter->State() != State_Stopped) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_NOT_STOPPED;
	}
	if (pmt) {
		VircamFormat f;
		if (!ParseMediaType(pmt, &f)) {
			LeaveCriticalSection(&m_cs);
			return VFW_E_TYPE_NOT_ACCEPTED;
		}
		HRESULT hr = TryConnect(pReceivePin, f);
		LeaveCriticalSection(&m_cs);
		return hr;
	}
	if (m_hasPreferred) {
		HRESULT hr = TryConnect(pReceivePin, m_preferred);
		if (SUCCEEDED(hr)) {
			LeaveCriticalSection(&m_cs);
			return hr;
		}
	}
	for (int i = 0; i < kCapCount; i++) {
		VircamFormat f = CapsFormat(i);
		if (m_hasPreferred && SameFormat(f, m_preferred))
			continue;
		HRESULT hr = TryConnect(pReceivePin, f);
		if (SUCCEEDED(hr)) {
			LeaveCriticalSection(&m_cs);
			return hr;
		}
	}
	LeaveCriticalSection(&m_cs);
	return VFW_E_NO_ACCEPTABLE_TYPES;
}

HRESULT STDMETHODCALLTYPE VircamPin::ReceiveConnection(IPin* pConnector, const AM_MEDIA_TYPE* pmt)
{
	(void)pConnector;
	(void)pmt;
	return E_UNEXPECTED; /* output pin: never accepts an incoming connection */
}

HRESULT STDMETHODCALLTYPE VircamPin::Disconnect()
{
	EnterCriticalSection(&m_cs);
	if (!m_connected) {
		LeaveCriticalSection(&m_cs);
		return S_FALSE;
	}
	LeaveCriticalSection(&m_cs);
	m_filter->Stop();
	EnterCriticalSection(&m_cs);
	if (!m_connected) {
		LeaveCriticalSection(&m_cs);
		return S_FALSE;
	}
	m_connected = false;
	IPin* peer = m_peer;
	m_peer = nullptr;
	AM_MEDIA_TYPE mt = m_mt;
	ZeroMemory(&m_mt, sizeof(m_mt));
	LeaveCriticalSection(&m_cs);
	m_filter->BreakConnect();
	if (peer) {
		peer->Disconnect();
		peer->Release();
	}
	FreeMediaTypeFields(&mt);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::ConnectedTo(IPin** pPin)
{
	if (!pPin)
		return E_POINTER;
	EnterCriticalSection(&m_cs);
	if (!m_connected || !m_peer) {
		*pPin = nullptr;
		LeaveCriticalSection(&m_cs);
		return VFW_E_NOT_CONNECTED;
	}
	*pPin = m_peer;
	m_peer->AddRef();
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::ConnectionMediaType(AM_MEDIA_TYPE* pmt)
{
	if (!pmt)
		return E_POINTER;
	EnterCriticalSection(&m_cs);
	if (!m_connected) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_NOT_CONNECTED;
	}
	bool ok = CopyIntoMediaType(pmt, &m_mt);
	LeaveCriticalSection(&m_cs);
	if (!ok)
		return E_OUTOFMEMORY;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryPinInfo(PIN_INFO* pInfo)
{
	if (!pInfo)
		return E_POINTER;
	pInfo->pFilter = static_cast<IBaseFilter*>(m_filter);
	if (pInfo->pFilter)
		pInfo->pFilter->AddRef();
	pInfo->dir = PINDIR_OUTPUT;
	wcsncpy_s(pInfo->achName, kPinName, _TRUNCATE);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryDirection(PIN_DIRECTION* pPinDir)
{
	if (!pPinDir)
		return E_POINTER;
	*pPinDir = PINDIR_OUTPUT;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryId(LPWSTR* Id)
{
	if (!Id)
		return E_POINTER;
	size_t len = wcslen(kPinName) + 1;
	*Id = (LPWSTR)CoTaskMemAlloc(len * sizeof(WCHAR));
	if (!*Id)
		return E_OUTOFMEMORY;
	wcsncpy_s(*Id, len, kPinName, _TRUNCATE);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryAccept(const AM_MEDIA_TYPE* pmt)
{
	if (!pmt)
		return E_POINTER;
	VircamFormat f;
	if (!ParseMediaType(pmt, &f))
		return S_FALSE;
	/* IPin::QueryAccept: S_OK means the pin accepts the type now or after a
	   pin reconnection. A connected pin switches formats through Disconnect +
	   Connect, which updates the worker's format; graphs that route a capture
	   pin through the Smart Tee ask this while reconnecting the upstream pin
	   to the type a renderer wants. */
	return S_OK;
}
HRESULT STDMETHODCALLTYPE VircamPin::EnumMediaTypes(IEnumMediaTypes** ppEnum)
{
	if (!ppEnum)
		return E_POINTER;
	VircamEnumMediaTypes* e = new (std::nothrow) VircamEnumMediaTypes(0);
	if (!e)
		return E_OUTOFMEMORY;
	*ppEnum = e;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::QueryInternalConnections(IPin** apPin, ULONG* nPin)
{
	(void)apPin;
	if (nPin)
		*nPin = 0;
	return E_NOTIMPL;
}

HRESULT STDMETHODCALLTYPE VircamPin::EndOfStream() { return E_NOTIMPL; }
HRESULT STDMETHODCALLTYPE VircamPin::BeginFlush() { return E_NOTIMPL; }
HRESULT STDMETHODCALLTYPE VircamPin::EndFlush() { return E_NOTIMPL; }

HRESULT STDMETHODCALLTYPE VircamPin::NewSegment(REFERENCE_TIME tStart, REFERENCE_TIME tStop, double dRate)
{
	(void)tStart;
	(void)tStop;
	(void)dRate;
	return E_NOTIMPL;
}

HRESULT STDMETHODCALLTYPE VircamPin::SetFormat(AM_MEDIA_TYPE* pmt)
{
	if (!pmt)
		return E_POINTER;
	VircamFormat f;
	EnterCriticalSection(&m_cs);
	if (m_connected) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_ALREADY_CONNECTED;
	}
	if (m_filter->State() != State_Stopped) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_NOT_STOPPED;
	}
	if (!ParseMediaType(pmt, &f)) {
		LeaveCriticalSection(&m_cs);
		return VFW_E_TYPE_NOT_ACCEPTED;
	}
	m_preferred = f;
	m_hasPreferred = true;
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::GetFormat(AM_MEDIA_TYPE** ppmt)
{
	if (!ppmt)
		return E_POINTER;
	VircamFormat f;
	EnterCriticalSection(&m_cs);
	if (m_connected)
		f = m_format;
	else if (m_hasPreferred)
		f = m_preferred;
	else
		f = CapsFormat(0);
	LeaveCriticalSection(&m_cs);
	AM_MEDIA_TYPE mt;
	if (!BuildMediaType(&mt, f))
		return E_OUTOFMEMORY;
	AM_MEDIA_TYPE* out = (AM_MEDIA_TYPE*)CoTaskMemAlloc(sizeof(AM_MEDIA_TYPE));
	if (!out) {
		FreeMediaTypeFields(&mt);
		return E_OUTOFMEMORY;
	}
	memcpy(out, &mt, sizeof(*out));
	*ppmt = out;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::GetNumberOfCapabilities(int* piCount, int* piSize)
{
	if (!piCount || !piSize)
		return E_POINTER;
	*piCount = kCapCount;
	*piSize = (int)sizeof(VIDEO_STREAM_CONFIG_CAPS);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::GetStreamCaps(int iIndex, AM_MEDIA_TYPE** ppmt, BYTE* pSCC)
{
	if (!ppmt || !pSCC)
		return E_POINTER;
	if (iIndex < 0 || iIndex >= kCapCount)
		return E_INVALIDARG;
	VircamFormat f = CapsFormat(iIndex);
	AM_MEDIA_TYPE mt;
	if (!BuildMediaType(&mt, f))
		return E_OUTOFMEMORY;
	AM_MEDIA_TYPE* out = (AM_MEDIA_TYPE*)CoTaskMemAlloc(sizeof(AM_MEDIA_TYPE));
	if (!out) {
		FreeMediaTypeFields(&mt);
		return E_OUTOFMEMORY;
	}
	memcpy(out, &mt, sizeof(*out));
	*ppmt = out;

	VIDEO_STREAM_CONFIG_CAPS caps;
	ZeroMemory(&caps, sizeof(caps));
	caps.guid = FORMAT_VideoInfo;
	caps.VideoStandard = AnalogVideo_None;
	caps.InputSize.cx = f.width;
	caps.InputSize.cy = f.height;
	caps.MinCroppingSize = caps.InputSize;
	caps.MaxCroppingSize = caps.InputSize;
	caps.CropGranularityX = 1;
	caps.CropGranularityY = 1;
	caps.CropAlignX = 1;
	caps.CropAlignY = 1;
	caps.MinOutputSize = caps.InputSize;
	caps.MaxOutputSize = caps.InputSize;
	caps.OutputGranularityX = 1;
	caps.OutputGranularityY = 1;
	caps.MinFrameInterval = f.avg;
	caps.MaxFrameInterval = f.avg;
	int64_t frameBits = (int64_t)vircam_frame_bytes(f.width, f.height, f.format) * 8;
	int64_t bps64 = f.avg > 0 ? (frameBits * 10000000LL) / f.avg : frameBits;
	if (bps64 > LONG_MAX)
		bps64 = LONG_MAX;
	long bps = (long)bps64;
	caps.MinBitsPerSecond = bps;
	caps.MaxBitsPerSecond = bps;
	memcpy(pSCC, &caps, sizeof(caps));
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamPin::Set(REFGUID, DWORD, LPVOID, DWORD, LPVOID, DWORD)
{
	return E_NOTIMPL;
}

HRESULT STDMETHODCALLTYPE VircamPin::Get(REFGUID guidPropSet, DWORD dwPropID, LPVOID pInstanceData,
                                         DWORD cbInstanceData, LPVOID pPropData, DWORD cbPropData,
                                         DWORD* pcbReturned)
{
	(void)pInstanceData;
	(void)cbInstanceData;
	if (!pcbReturned)
		return E_POINTER;
	*pcbReturned = 0;
	if (IsEqualGUID(guidPropSet, AMPROPSETID_Pin) && dwPropID == AMPROPERTY_PIN_CATEGORY) {
		*pcbReturned = sizeof(GUID);
		if (!pPropData || cbPropData < sizeof(GUID))
			return pPropData ? E_INVALIDARG : S_OK;
		memcpy(pPropData, &PIN_CATEGORY_CAPTURE, sizeof(GUID));
		return S_OK;
	}
	return E_NOTIMPL;
}

HRESULT STDMETHODCALLTYPE VircamPin::QuerySupported(REFGUID guidPropSet, DWORD dwPropID,
                                                    DWORD* pTypeSupport)
{
	if (!pTypeSupport)
		return E_POINTER;
	*pTypeSupport = 0;
	if (IsEqualGUID(guidPropSet, AMPROPSETID_Pin) && dwPropID == AMPROPERTY_PIN_CATEGORY) {
		/* KSPROPERTY_TYPE_GET (ks.h): the property is read-only. */
		*pTypeSupport = 0x1;
		return S_OK;
	}
	return E_NOTIMPL;
}

/* ---------------------------------------------------------------------- */
/* VircamFilter                                                            */

VircamFilter::VircamFilter()
	: m_ref(1),
	  m_state(State_Stopped),
	  m_stopRequested(0),
	  m_runEpoch(0),
	  m_runStart(0),
	  m_realStart(0),
	  m_wake(nullptr),
	  m_thread(nullptr),
	  m_clock(nullptr),
	  m_graph(nullptr),
	  m_pin(nullptr),
	  m_input(nullptr),
	  m_peerPin(nullptr),
	  m_alloc(nullptr),
	  m_ownAlloc(false),
	  m_frameBytes(0),
	  m_outW(0),
	  m_outH(0),
	  m_outFmt(VIRCAM_NV12),
	  m_readerOpen(false),
	  m_readerOnDedicated(false),
	  m_lastSwitchTry(0),
	  m_attached(false),
	  m_attachedGen(0),
	  m_aliveChecked(false),
	  m_producerAlive(false),
	  m_lastOpenTry(0),
	  m_lastAliveCheck(0),
	  m_frame(nullptr),
	  m_frameSeq(0),
	  m_frameFmt(-1),
	  m_haveFrame(false),
	  m_nv12RGBA(nullptr),
	  m_nv12RGBACap(0),
	  m_qpcFreq(10000000)
{
	ZeroMemory(&m_format, sizeof(m_format));
	ZeroMemory(&m_reader, sizeof(m_reader));
	wcsncpy_s(m_name, kFriendlyName, _TRUNCATE);
	InitializeCriticalSection(&m_cs);
	InitializeCriticalSection(&m_stateCs);
	m_wake = CreateEventW(nullptr, FALSE, FALSE, nullptr);
	LARGE_INTEGER f;
	if (QueryPerformanceFrequency(&f) && f.QuadPart > 0)
		m_qpcFreq = f.QuadPart;
	m_pin = new (std::nothrow) VircamPin(this);
	InterlockedIncrement(&g_cServerLocks);
}

VircamFilter::~VircamFilter()
{
	Stop();
	BreakConnect();
	if (m_pin) {
		delete m_pin;
		m_pin = nullptr;
	}
	if (m_wake) {
		CloseHandle(m_wake);
		m_wake = nullptr;
	}
	if (m_clock) {
		m_clock->Release();
		m_clock = nullptr;
	}
	/* m_graph is stored without a reference (see JoinFilterGraph). */
	m_graph = nullptr;
	DeleteCriticalSection(&m_stateCs);
	DeleteCriticalSection(&m_cs);
	InterlockedDecrement(&g_cServerLocks);
}

HRESULT STDMETHODCALLTYPE VircamFilter::QueryInterface(REFIID riid, void** ppv)
{
	if (!ppv)
		return E_POINTER;
	if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IPersist)) ||
	    IsEqualIID(riid, __uuidof(IMediaFilter)) || IsEqualIID(riid, __uuidof(IBaseFilter))) {
		*ppv = static_cast<IBaseFilter*>(this);
		AddRef();
		return S_OK;
	}
	*ppv = nullptr;
	return E_NOINTERFACE;
}

ULONG STDMETHODCALLTYPE VircamFilter::AddRef() { return (ULONG)InterlockedIncrement(&m_ref); }

ULONG STDMETHODCALLTYPE VircamFilter::Release()
{
	LONG n = InterlockedDecrement(&m_ref);
	if (n == 0) {
		delete this;
		return 0;
	}
	return (ULONG)n;
}

HRESULT STDMETHODCALLTYPE VircamFilter::GetClassID(CLSID* pClassID)
{
	if (!pClassID)
		return E_POINTER;
	*pClassID = kVircamCLSID;
	return S_OK;
}

FILTER_STATE VircamFilter::State()
{
	EnterCriticalSection(&m_cs);
	FILTER_STATE s = m_state;
	LeaveCriticalSection(&m_cs);
	return s;
}

HRESULT VircamFilter::EnsureWorker()
{
	if (!m_alloc || !m_input)
		return VFW_E_NOT_CONNECTED;
	HRESULT hr = m_alloc->Commit();
	if (FAILED(hr))
		return hr;
	InterlockedExchange(&m_stopRequested, 0);
	uintptr_t th = _beginthreadex(nullptr, 0, &VircamFilter::ThreadEntry, this, 0, nullptr);
	if (!th) {
		m_alloc->Decommit();
		return E_OUTOFMEMORY;
	}
	EnterCriticalSection(&m_cs);
	m_thread = (HANDLE)th;
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

unsigned __stdcall VircamFilter::ThreadEntry(void* arg)
{
	static_cast<VircamFilter*>(arg)->Worker();
	return 0;
}

HRESULT STDMETHODCALLTYPE VircamFilter::Stop()
{
	EnterCriticalSection(&m_stateCs);
	EnterCriticalSection(&m_cs);
	FILTER_STATE prev = m_state;
	m_stopRequested = 1;
	m_state = State_Stopped;
	LeaveCriticalSection(&m_cs);
	if (m_wake)
		SetEvent(m_wake);
	/* Decommit only an allocator this filter created: our VircamAllocator's
	   Decommit wakes a worker blocked in GetBuffer, while a peer-owned
	   allocator has no such contract (the worker polls those instead). */
	if (m_alloc && m_ownAlloc)
		m_alloc->Decommit();
	if (prev != State_Stopped && m_peerPin)
		m_peerPin->BeginFlush(); /* lets a peer pin reject a sample the worker is delivering */
	EnterCriticalSection(&m_cs);
	HANDLE th = m_thread;
	m_thread = nullptr;
	LeaveCriticalSection(&m_cs);
	if (th) {
		WaitForSingleObject(th, INFINITE);
		CloseHandle(th);
	}
	if (prev != State_Stopped && m_peerPin)
		m_peerPin->EndFlush();
	LeaveCriticalSection(&m_stateCs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::Pause()
{
	EnterCriticalSection(&m_stateCs);
	EnterCriticalSection(&m_cs);
	bool connected = m_input != nullptr;
	bool haveThread = m_thread != nullptr;
	LeaveCriticalSection(&m_cs);
	if (!connected) {
		LeaveCriticalSection(&m_stateCs);
		return VFW_E_NOT_CONNECTED;
	}
	if (!haveThread) {
		HRESULT hr = EnsureWorker();
		if (FAILED(hr)) {
			LeaveCriticalSection(&m_stateCs);
			return hr;
		}
		m_peerPin->NewSegment(0, 0x7FFFFFFFFFFFFFFFLL, 1.0);
	}
	EnterCriticalSection(&m_cs);
	m_state = State_Paused;
	LeaveCriticalSection(&m_cs);
	if (m_wake)
		SetEvent(m_wake);
	LeaveCriticalSection(&m_stateCs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::Run(REFERENCE_TIME tStart)
{
	EnterCriticalSection(&m_stateCs);
	EnterCriticalSection(&m_cs);
	bool connected = m_input != nullptr;
	bool haveThread = m_thread != nullptr;
	LeaveCriticalSection(&m_cs);
	if (!connected) {
		LeaveCriticalSection(&m_stateCs);
		return VFW_E_NOT_CONNECTED;
	}
	if (!haveThread) {
		HRESULT hr = EnsureWorker();
		if (FAILED(hr)) {
			LeaveCriticalSection(&m_stateCs);
			return hr;
		}
	}
	HRESULT hr = m_peerPin->NewSegment(tStart, 0x7FFFFFFFFFFFFFFFLL, 1.0);
	if (FAILED(hr)) {
		if (!haveThread)
			Stop();
		LeaveCriticalSection(&m_stateCs);
		return hr;
	}
	REFERENCE_TIME real = NowRef();
	EnterCriticalSection(&m_cs);
	m_runStart = tStart;
	m_realStart = real;
	m_runEpoch++;
	m_state = State_Running;
	LeaveCriticalSection(&m_cs);
	if (m_wake)
		SetEvent(m_wake);
	LeaveCriticalSection(&m_stateCs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::GetState(DWORD dwMilliSecsTimeout, FILTER_STATE* State)
{
	(void)dwMilliSecsTimeout;
	if (!State)
		return E_POINTER;
	*State = this->State();
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::SetSyncSource(IReferenceClock* pClock)
{
	EnterCriticalSection(&m_cs);
	IReferenceClock* old = m_clock;
	m_clock = pClock;
	if (pClock)
		pClock->AddRef();
	LeaveCriticalSection(&m_cs);
	if (old)
		old->Release();
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::GetSyncSource(IReferenceClock** pClock)
{
	if (!pClock)
		return E_POINTER;
	EnterCriticalSection(&m_cs);
	*pClock = m_clock;
	if (*pClock)
		(*pClock)->AddRef();
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::EnumPins(IEnumPins** ppEnum)
{
	if (!ppEnum)
		return E_POINTER;
	VircamEnumPins* e = new (std::nothrow) VircamEnumPins(this);
	if (!e)
		return E_OUTOFMEMORY;
	*ppEnum = e;
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::FindPin(LPCWSTR Id, IPin** ppPin)
{
	if (!ppPin)
		return E_POINTER;
	*ppPin = nullptr;
	if (!Id || !m_pin)
		return VFW_E_NOT_FOUND;
	if (_wcsicmp(Id, kPinName) != 0)
		return VFW_E_NOT_FOUND;
	return m_pin->QueryInterface(__uuidof(IPin), (void**)ppPin);
}

HRESULT STDMETHODCALLTYPE VircamFilter::QueryFilterInfo(FILTER_INFO* pInfo)
{
	if (!pInfo)
		return E_POINTER;
	EnterCriticalSection(&m_cs);
	wcsncpy_s(pInfo->achName, m_name, _TRUNCATE);
	pInfo->pGraph = m_graph;
	if (pInfo->pGraph)
		pInfo->pGraph->AddRef();
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::JoinFilterGraph(IFilterGraph* pGraph, LPCWSTR pName)
{
	/* Like CBaseFilter, the graph is stored without AddRef: the graph owns its
	   filters, so taking a reference here would form a filter<->graph cycle that
	   keeps both alive after the host drops the graph. QueryFilterInfo AddRefs
	   the pointer for its caller. The host clears m_graph (JoinFilterGraph(NULL),
	   done by IFilterGraph::RemoveFilter) before releasing the graph. */
	EnterCriticalSection(&m_cs);
	m_graph = pGraph;
	if (pName && *pName)
		wcsncpy_s(m_name, pName, _TRUNCATE);
	else
		wcsncpy_s(m_name, kFriendlyName, _TRUNCATE);
	LeaveCriticalSection(&m_cs);
	return S_OK;
}

HRESULT STDMETHODCALLTYPE VircamFilter::QueryVendorInfo(LPWSTR* pVendorInfo)
{
	if (!pVendorInfo)
		return E_POINTER;
	*pVendorInfo = nullptr;
	return E_NOTIMPL;
}

HRESULT VircamFilter::CompleteConnect(IPin* peerPin, const VircamFormat& f)
{
	IMemInputPin* input = nullptr;
	HRESULT hr = peerPin->QueryInterface(__uuidof(IMemInputPin), (void**)&input);
	if (FAILED(hr) || !input)
		return VFW_E_TYPE_NOT_ACCEPTED;

	IMemAllocator* alloc = nullptr;
	bool ownAlloc = false;
	hr = input->GetAllocator(&alloc);
	if (FAILED(hr) || !alloc) {
		alloc = new (std::nothrow) VircamAllocator();
		if (!alloc) {
			input->Release();
			return E_OUTOFMEMORY;
		}
		ownAlloc = true;
	}

	ALLOCATOR_PROPERTIES req, actual;
	ZeroMemory(&req, sizeof(req));
	ZeroMemory(&actual, sizeof(actual));
	req.cBuffers = 2;
	req.cbBuffer = vircam_frame_bytes(f.width, f.height, f.format);
	req.cbAlign = 1;
	req.cbPrefix = 0;
	long need = req.cbBuffer;
	hr = alloc->SetProperties(&req, &actual);
	if (SUCCEEDED(hr) && actual.cbBuffer < need)
		hr = VFW_E_BUFFER_OVERFLOW;
	if (FAILED(hr)) {
		/* A peer-owned allocator may already be committed with a buffer big
		   enough for the picture; accept that instead of failing. */
		ALLOCATOR_PROPERTIES cur;
		ZeroMemory(&cur, sizeof(cur));
		if (SUCCEEDED(alloc->GetProperties(&cur)) && cur.cbBuffer >= need && cur.cBuffers >= 1) {
			hr = S_OK;
		}
	}
	if (FAILED(hr)) {
		alloc->Release();
		input->Release();
		return hr;
	}

	/* DirectShow's allocator contract (CBaseOutputPin::DecideAllocator): tell
	   the input pin which allocator the stream will use, even when it is the
	   allocator the pin itself handed us. Intermediary filters rely on it: the
	   Smart Tee that CaptureGraphBuilder2 inserts between a capture pin and a
	   renderer records the allocator announced by NotifyAllocator, and its own
	   output connection fails with E_POINTER when none was announced. */
	hr = input->NotifyAllocator(alloc, FALSE);
	if (FAILED(hr)) {
		alloc->Release();
		input->Release();
		return hr;
	}

	m_input = input; /* owns the QueryInterface reference */
	m_peerPin = peerPin;
	m_peerPin->AddRef();
	m_alloc = alloc; /* owns the GetAllocator/new reference */
	m_ownAlloc = ownAlloc;
	m_format = f;
	m_frameBytes = (int)need;
	m_outW = f.width;
	m_outH = f.height;
	m_outFmt = f.format;
	return S_OK;
}

void VircamFilter::BreakConnect()
{
	if (m_alloc) {
		m_alloc->Release();
		m_alloc = nullptr;
		m_ownAlloc = false;
	}
	if (m_peerPin) {
		m_peerPin->Release();
		m_peerPin = nullptr;
	}
	if (m_input) {
		m_input->Release();
		m_input = nullptr;
	}
}

REFERENCE_TIME VircamFilter::NowRef()
{
	IReferenceClock* clock = nullptr;
	EnterCriticalSection(&m_cs);
	clock = m_clock;
	if (clock)
		clock->AddRef();
	LeaveCriticalSection(&m_cs);
	if (clock) {
		REFERENCE_TIME now = 0;
		HRESULT hr = clock->GetTime(&now);
		clock->Release();
		if (SUCCEEDED(hr))
			return now;
	}
	LARGE_INTEGER c;
	QueryPerformanceCounter(&c);
	LONGLONG f = m_qpcFreq > 0 ? m_qpcFreq : 10000000;
	return (REFERENCE_TIME)((c.QuadPart / f) * 10000000LL + ((c.QuadPart % f) * 10000000LL) / f);
}

static uint64_t QpcNowNs(LONGLONG freq)
{
	LARGE_INTEGER c;
	QueryPerformanceCounter(&c);
	LONGLONG f = freq > 0 ? freq : 10000000;
	return (uint64_t)(c.QuadPart / f) * 1000000000ull + (uint64_t)((c.QuadPart % f) * 1000000000LL / f);
}

static bool ProcessAlive(uint32_t pid)
{
	if (pid == 0)
		return false;
	HANDLE h = OpenProcess(SYNCHRONIZE, FALSE, pid);
	if (!h)
		return GetLastError() != ERROR_INVALID_PARAMETER;
	DWORD wait = WaitForSingleObject(h, 0);
	CloseHandle(h);
	return wait == WAIT_TIMEOUT;
}

/* Sections the filter reads: the receiver's dedicated virtual-camera section
   first, then the OBS section (the legacy path for a receiver that does not
   create the dedicated one). The MIRRPANE_VCAM_SECTION / MIRRPANE_VIRCAM_SECTION
   environment variables override the names for the self-test, so it never
   touches a running receiver's sections. */
static void reader_section_names(wchar_t *dedicated, size_t dedicated_cap, wchar_t *legacy, size_t legacy_cap)
{
#ifdef MIRRPANE_ENABLE_TEST_HOOKS
	DWORD n = GetEnvironmentVariableW(L"MIRRPANE_VCAM_SECTION", dedicated, (DWORD)dedicated_cap);
	if (n == 0 || n >= dedicated_cap)
		wcscpy_s(dedicated, dedicated_cap, MIRRPANE_VCAM_SECTION);
	n = GetEnvironmentVariableW(L"MIRRPANE_VIRCAM_SECTION", legacy, (DWORD)legacy_cap);
	if (n == 0 || n >= legacy_cap)
		wcscpy_s(legacy, legacy_cap, MIRRPANE_OBS_SECTION);
#else
	wcscpy_s(dedicated, dedicated_cap, MIRRPANE_VCAM_SECTION);
	wcscpy_s(legacy, legacy_cap, MIRRPANE_OBS_SECTION);
#endif
}

bool VircamFilter::EnsureReaderOpen()
{
	if (m_readerOpen) {
		MaybeSwitchSection();
		return true;
	}
	ULONGLONG tick = GetTickCount64();
	if (m_lastOpenTry != 0 && tick - m_lastOpenTry < 250)
		return false;
	m_lastOpenTry = tick ? tick : 1;

	wchar_t dedicated[260];
	wchar_t legacy[260];
	reader_section_names(dedicated, 260, legacy, 260);
	struct mirrpane_reader next;
	bool ok = mirrpane_open_named(&next, dedicated);
	bool onDedicated = ok;
	if (ok && !ProcessAlive(mirrpane_producer_pid(&next))) {
		/* The dedicated section is left over from a receiver that exited. A
		   receiver that does not create it (an older build) may be publishing
		   in the OBS section instead, so prefer that when it exists. Without
		   it, keep the dedicated mapping: a new receiver adopts the existing
		   section and the liveness poll in UpdateFrame sees it. */
		struct mirrpane_reader legacyReader;
		if (mirrpane_open_named(&legacyReader, legacy)) {
			mirrpane_close(&next);
			next = legacyReader;
			onDedicated = false;
		}
	} else if (!ok) {
		/* No dedicated section: an older receiver (or one that could not
		   create it) publishes for the camera in the OBS section, whose
		   legacy camera words the filter uses as before. */
		ok = mirrpane_open_named(&next, legacy);
		onDedicated = false;
	}
	m_readerOpen = ok;
	if (ok) {
		m_reader = next;
		m_readerOnDedicated = onDedicated;
		m_lastSwitchTry = 0;
		m_attached = false;
		m_attachedGen = 0;
		m_aliveChecked = false;
		m_haveFrame = false;
		m_frameSeq = 0;
	}
	return ok;
}

/* Keeps the reader on a section with a live producer. On the OBS section it
   switches to the dedicated section once a live receiver owns one (a
   restarted or upgraded receiver). On the dedicated section, if that
   receiver exits, it falls back to a live OBS section (an older receiver).
   While the current section's producer is alive on the dedicated section
   nothing else is tried; a dead section without a live alternative stays
   mapped, so a receiver that adopts it is noticed by the liveness poll. */
void VircamFilter::MaybeSwitchSection()
{
	ULONGLONG tick = GetTickCount64();
	if (m_lastSwitchTry != 0 && tick - m_lastSwitchTry < 1000)
		return;
	m_lastSwitchTry = tick ? tick : 1;

	if (m_readerOnDedicated && ProcessAlive(mirrpane_producer_pid(&m_reader)))
		return;

	wchar_t dedicated[260];
	wchar_t legacy[260];
	reader_section_names(dedicated, 260, legacy, 260);
	bool targetDedicated = !m_readerOnDedicated;
	struct mirrpane_reader next;
	if (!mirrpane_open_named(&next, targetDedicated ? dedicated : legacy))
		return;
	if (!ProcessAlive(mirrpane_producer_pid(&next))) {
		mirrpane_close(&next);
		return;
	}
	/* Leave the old section: this instance stops counting as a camera there.
	   The detached word is cleared only when the last instance attached to
	   that section has migrated, and another instance still on it re-stamps
	   its words on its next frame. */
	if (m_attached) {
		m_attached = false;
		vcam_detach_count(&m_reader, m_readerOnDedicated);
	}
	mirrpane_close(&m_reader);
	m_reader = next;
	m_readerOnDedicated = targetDedicated;
	m_attached = false;
	m_attachedGen = 0;
	m_aliveChecked = false;
	m_haveFrame = false;
	m_frameSeq = 0;
}

void VircamFilter::UpdateFrame()
{
	if (!m_frame)
		return;
	if (!m_readerOpen) {
		vircam_fill_black(m_frame, m_outW, m_outH, m_outFmt);
		return;
	}
	ULONGLONG tick = GetTickCount64();
	if (!m_aliveChecked || tick - m_lastAliveCheck >= 250) {
		m_aliveChecked = true;
		m_lastAliveCheck = tick;
		m_producerAlive = ProcessAlive(mirrpane_producer_pid(&m_reader));
	}

	/* Ask the receiver for the picture at the negotiated size and format: a
	   tightly packed NV12 frame already scaled and letterboxed for us, which
	   the NV12 path below copies (or re-packs) with no scaling. The words are
	   stamped in whichever section the reader opened: the dedicated
	   virtual-camera section when the receiver provides it, else the OBS
	   section (legacy). Producers that do not know the request word ignore it
	   and publish CPU RGBA. */
	mirrpane_vcam_set_request(&m_reader, (uint32_t)m_outW, (uint32_t)m_outH, (uint32_t)m_outFmt);

	uint64_t nowNs = QpcNowNs(m_qpcFreq);
	uint64_t gen = mirrpane_generation(&m_reader);
	if (!m_attached || gen != m_attachedGen) {
		if (!m_attached) {
			/* First attach of this reader to this section: count this filter
			   instance so the attach word is cleared only when the last
			   instance attached to the same section stops or migrates. */
			vcam_attach_count(m_readerOnDedicated);
			m_attached = true;
		}
		mirrpane_vcam_attach(&m_reader, MIRRPANE_VCAM_ATTACHED, nowNs);
		m_attachedGen = gen;
		m_haveFrame = false;
		m_frameSeq = 0;
	} else {
		mirrpane_vcam_heartbeat(&m_reader, MIRRPANE_VCAM_ATTACHED, nowNs);
	}

	if (m_producerAlive) {
		struct mirrpane_picture pic;
		if (mirrpane_lock_picture(&m_reader, &pic)) {
			bool adopted = false;
			if (pic.format == MIRRPANE_FORMAT_NV12) {
				if (pic.color == MIRRPANE_NV12_COLOR_BT709_STUDIO &&
				    (int)pic.width == m_outW && (int)pic.height == m_outH) {
					/* The producer already scaled and letterboxed this picture for
					   the negotiated output: copy it (NV12), interleave it (YUY2)
					   or convert it back to RGB (RGB24), with no scaling here. */
					if (!m_haveFrame || pic.seq != m_frameSeq || m_frameFmt != (int)m_outFmt) {
						vircam_render_nv12(pic.pixels, m_outW, m_outH, m_frame, m_outFmt);
						m_frameSeq = pic.seq;
						m_frameFmt = (int)m_outFmt;
						m_haveFrame = true;
					}
					adopted = true;
				} else if (pic.color == MIRRPANE_NV12_COLOR_BT709_STUDIO) {
					/* Another camera instance negotiated a different size: go
					   through the RGBA scaler so this instance still shows the
					   picture. */
					size_t need = (size_t)pic.width * pic.height * 4;
					if (m_nv12RGBACap < need) {
						free(m_nv12RGBA);
						m_nv12RGBA = (uint8_t*)malloc(need);
						m_nv12RGBACap = m_nv12RGBA ? need : 0;
					}
					if (m_nv12RGBA) {
						if (!m_haveFrame || pic.seq != m_frameSeq || m_frameFmt != (int)m_outFmt) {
							vircam_nv12_to_rgba(pic.pixels, (int)pic.width, (int)pic.height, m_nv12RGBA);
							vircam_render(m_nv12RGBA, (int)pic.width, (int)pic.height, (int)pic.width * 4, 0,
							              m_frame, m_outW, m_outH, m_outFmt);
							m_frameSeq = pic.seq;
							m_frameFmt = (int)m_outFmt;
							m_haveFrame = true;
						}
						/* The cached picture is still valid when the same
						   sequence is polled again, so keep it adopted. */
						adopted = true;
					}
				}
			} else if (pic.format == MIRRPANE_FORMAT_RGBA) {
				if (!m_haveFrame || pic.seq != m_frameSeq || m_frameFmt != (int)m_outFmt) {
					vircam_render(pic.pixels, (int)pic.width, (int)pic.height, (int)pic.stride, 0,
					              m_frame, m_outW, m_outH, m_outFmt);
					m_frameSeq = pic.seq;
					m_frameFmt = (int)m_outFmt;
					m_haveFrame = true;
				}
				adopted = true;
			}
			mirrpane_unlock_picture(&m_reader, &pic, adopted);
			if (!adopted)
				m_haveFrame = false;
		} else if (mirrpane_publish(&m_reader) == 0) {
			/* No picture is published (mirroring stopped or the receiver
			   reset its stream): show black rather than the last frame. A
			   busy slot while a picture is published keeps the previous
			   frame to avoid flicker. */
			m_haveFrame = false;
		}
	} else {
		m_haveFrame = false;
	}

	if (!m_haveFrame)
		vircam_fill_black(m_frame, m_outW, m_outH, m_outFmt);
}

/* Hands one frame to the downstream pin. S_OK when the frame was delivered or
   deliberately dropped (the peer rejected it, for example while flushing);
   a failure HRESULT when the stream should stop (allocator error, stale
   sample, or IMemInputPin::Receive failed). */
HRESULT VircamFilter::DeliverFrame(bool preroll, REFERENCE_TIME start, REFERENCE_TIME end)
{
	if (!m_input || !m_alloc || !m_frame)
		return VFW_E_NOT_CONNECTED;
	IMediaSample* sample = nullptr;
	HRESULT hr;
	if (m_ownAlloc) {
		/* Our VircamAllocator's Decommit wakes a blocked GetBuffer (see Stop). */
		hr = m_alloc->GetBuffer(&sample, nullptr, nullptr, 0);
	} else {
		/* Never block indefinitely in a peer-owned allocator: its Decommit has
		   no wake contract, so Stop() could wait forever. Poll with
		   AM_GBF_NOWAIT instead and re-check the stop request between tries. */
		for (;;) {
			if (InterlockedCompareExchange(&m_stopRequested, 0, 0) != 0)
				return S_FALSE;
			hr = m_alloc->GetBuffer(&sample, nullptr, nullptr, AM_GBF_NOWAIT);
			if (SUCCEEDED(hr) && sample)
				break;
			if (hr == VFW_E_TIMEOUT) {
				Sleep(2);
				continue;
			}
			return FAILED(hr) ? hr : E_FAIL;
		}
	}
	if (FAILED(hr) || !sample)
		return FAILED(hr) ? hr : E_FAIL;
	BYTE* dst = nullptr;
	if (FAILED(sample->GetPointer(&dst)) || !dst) {
		sample->Release();
		return E_FAIL;
	}
	if (sample->GetSize() < m_frameBytes) {
		/* A stale sample from a smaller format (or a peer allocator handing
		   out undersized buffers): never copy past the sample's buffer. */
		sample->Release();
		return E_FAIL;
	}
	if (m_frameBytes > 0)
		memcpy(dst, m_frame, (size_t)m_frameBytes);
	if (FAILED(sample->SetActualDataLength(m_frameBytes))) {
		sample->Release();
		return E_FAIL;
	}
	sample->SetTime(&start, &end);
	sample->SetSyncPoint(TRUE);
	sample->SetPreroll(preroll ? TRUE : FALSE);
	sample->SetDiscontinuity(FALSE);
	hr = m_input->Receive(sample);
	sample->Release();
	if (hr == S_FALSE) {
		/* The peer rejected this sample: drop it and keep streaming. */
		return S_OK;
	}
	return hr;
}

void VircamFilter::Worker()
{
	timeBeginPeriod(1);
	m_readerOpen = false;
	m_readerOnDedicated = false;
	m_lastSwitchTry = 0;
	m_attached = false;
	m_attachedGen = 0;
	m_aliveChecked = false;
	m_producerAlive = false;
	m_lastOpenTry = 0;
	m_lastAliveCheck = 0;
	m_haveFrame = false;
	m_frameSeq = 0;
	m_frameFmt = -1;
	if (m_frameBytes > 0) {
		m_frame = (uint8_t*)malloc((size_t)m_frameBytes);
		if (m_frame)
			vircam_fill_black(m_frame, m_outW, m_outH, m_outFmt);
	}

	const REFERENCE_TIME dur = m_format.avg > 0 ? m_format.avg : 333333;
	UINT64 frameIndex = 0;
	bool wasRunning = false;
	bool pausedPrerolled = false;
	LONG seenEpoch = 0;

	while (InterlockedCompareExchange(&m_stopRequested, 0, 0) == 0) {
		FILTER_STATE state;
		LONG epoch;
		REFERENCE_TIME runStart;
		REFERENCE_TIME realStart;
		EnterCriticalSection(&m_cs);
		state = m_state;
		epoch = m_runEpoch;
		runStart = m_runStart;
		realStart = m_realStart;
		LeaveCriticalSection(&m_cs);

		if (state == State_Stopped) {
			wasRunning = false;
			pausedPrerolled = false;
			WaitForSingleObject(m_wake, 20);
			continue;
		}
		if (!m_frame) {
			WaitForSingleObject(m_wake, 50);
			continue;
		}

		if (state == State_Paused) {
			wasRunning = false;
			if (!pausedPrerolled) {
				pausedPrerolled = true;
				EnsureReaderOpen();
				UpdateFrame();
				if (FAILED(DeliverFrame(true, 0, dur)))
					break;
			} else {
				WaitForSingleObject(m_wake, 50);
			}
			continue;
		}

		/* Running */
		if (!wasRunning || epoch != seenEpoch) {
			wasRunning = true;
			seenEpoch = epoch;
			frameIndex = 0;
			pausedPrerolled = false;
		}

		REFERENCE_TIME now = NowRef();
		REFERENCE_TIME elapsed = now - realStart;
		if (elapsed < 0)
			elapsed = 0;
		REFERENCE_TIME target = (REFERENCE_TIME)(frameIndex * (UINT64)dur);
		if (elapsed + 5000 < target) {
			REFERENCE_TIME remain = target - elapsed;
			DWORD waitMs = (DWORD)((remain + 9999) / 10000);
			if (waitMs < 1)
				waitMs = 1;
			if (waitMs > 20)
				waitMs = 20;
			WaitForSingleObject(m_wake, waitMs);
			continue;
		}
		if (elapsed > target + 4 * dur) {
			UINT64 skip = (UINT64)(elapsed / dur);
			if (skip > frameIndex)
				frameIndex = skip;
			target = (REFERENCE_TIME)(frameIndex * (UINT64)dur);
		}
		REFERENCE_TIME start = runStart + target;
		REFERENCE_TIME end = start + dur;
		EnsureReaderOpen();
		UpdateFrame();
		if (FAILED(DeliverFrame(false, start, end)))
			break;
		frameIndex++;
	}

	if (m_frame) {
		free(m_frame);
		m_frame = nullptr;
	}
	if (m_nv12RGBA) {
		free(m_nv12RGBA);
		m_nv12RGBA = nullptr;
		m_nv12RGBACap = 0;
	}
	if (m_readerOpen) {
		if (m_attached) {
			m_attached = false;
			/* Clear the attach word only when the last filter instance
			   attached to this section stops; the others keep heartbeating
			   it. */
			vcam_detach_count(&m_reader, m_readerOnDedicated);
		}
		mirrpane_close(&m_reader);
		m_readerOpen = false;
	}
	timeEndPeriod(1);
}

/* ---------------------------------------------------------------------- */
/* Class factory and DLL entry points                                      */

class VircamFactory : public IClassFactory {
public:
	VircamFactory() : m_ref(1) { InterlockedIncrement(&g_cServerLocks); }
	~VircamFactory() { InterlockedDecrement(&g_cServerLocks); }

	HRESULT STDMETHODCALLTYPE QueryInterface(REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		if (IsEqualIID(riid, __uuidof(IUnknown)) || IsEqualIID(riid, __uuidof(IClassFactory))) {
			*ppv = static_cast<IClassFactory*>(this);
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
	HRESULT STDMETHODCALLTYPE CreateInstance(IUnknown* pUnkOuter, REFIID riid, void** ppv) override
	{
		if (!ppv)
			return E_POINTER;
		*ppv = nullptr;
		if (pUnkOuter)
			return CLASS_E_NOAGGREGATION;
		VircamFilter* f = new (std::nothrow) VircamFilter();
		if (!f)
			return E_OUTOFMEMORY;
		HRESULT hr = f->QueryInterface(riid, ppv);
		f->Release();
		return hr;
	}
	HRESULT STDMETHODCALLTYPE LockServer(BOOL fLock) override
	{
		if (fLock)
			InterlockedIncrement(&g_cServerLocks);
		else
			InterlockedDecrement(&g_cServerLocks);
		return S_OK;
	}

private:
	LONG m_ref;
};

#ifndef MIRRPANE_VIRCAM_NO_DLLMAIN
extern "C" BOOL WINAPI DllMain(HINSTANCE hinst, DWORD reason, LPVOID reserved)
{
	(void)reserved;
	if (reason == DLL_PROCESS_ATTACH)
		g_hinst = hinst;
	return TRUE;
}
#endif

STDAPI DllGetClassObject(REFCLSID rclsid, REFIID riid, LPVOID* ppv)
{
	if (!ppv)
		return E_POINTER;
	*ppv = nullptr;
	if (!IsEqualIID(rclsid, kVircamCLSID))
		return CLASS_E_CLASSNOTAVAILABLE;
	VircamFactory* f = new (std::nothrow) VircamFactory();
	if (!f)
		return E_OUTOFMEMORY;
	HRESULT hr = f->QueryInterface(riid, ppv);
	f->Release();
	return hr;
}

STDAPI DllCanUnloadNow(void)
{
	return g_cServerLocks == 0 ? S_OK : S_FALSE;
}

static LSTATUS SetRegValue(HKEY root, const wchar_t* subkey, const wchar_t* value, DWORD type,
                           const void* data, DWORD bytes)
{
	HKEY key = nullptr;
	LSTATUS st = RegCreateKeyExW(root, subkey, 0, nullptr, 0, KEY_SET_VALUE, nullptr, &key, nullptr);
	if (st != ERROR_SUCCESS)
		return st;
	st = RegSetValueExW(key, value, 0, type, (const BYTE*)data, bytes);
	RegCloseKey(key);
	return st;
}

static LSTATUS SetRegString(HKEY root, const wchar_t* subkey, const wchar_t* value, const wchar_t* text)
{
	return SetRegValue(root, subkey, value, REG_SZ, text, (DWORD)((wcslen(text) + 1) * sizeof(wchar_t)));
}

/* OBS Virtual Camera's 88-byte FilterData blob (pins and formats description);
   apps that read it see the same pin layout as a standard capture device. */
static const BYTE kFilterData[] = {
	0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x20, 0x00, 0x01, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x30, 0x70, 0x69, 0x33, 0x08, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x30, 0x74, 0x79, 0x33, 0x00, 0x00, 0x00, 0x00,
	0x38, 0x00, 0x00, 0x00, 0x48, 0x00, 0x00, 0x00, 0x76, 0x69, 0x64, 0x73,
	0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71,
	0x4E, 0x56, 0x31, 0x32, 0x00, 0x00, 0x10, 0x00, 0x80, 0x00, 0x00, 0xAA,
	0x00, 0x38, 0x9B, 0x71,
};

/* The per-user class root the registration lives under. The self-test points
   MIRRPANE_VIRCAM_CLASSES_ROOT at a scratch key so exercising
   DllRegisterServer never touches the real registration. */
static void VircamClassesRoot(wchar_t* out, size_t count)
{
#ifdef MIRRPANE_ENABLE_TEST_HOOKS
	wchar_t value[256];
	DWORD n = GetEnvironmentVariableW(L"MIRRPANE_VIRCAM_CLASSES_ROOT", value, 256);
	if (n == 0 || n >= 256) {
		wcsncpy_s(out, count, L"Software\\Classes", _TRUNCATE);
		return;
	}
	size_t len = wcslen(value);
	while (len > 0 && value[len - 1] == L'\\')
		value[--len] = L'\0';
	if (len == 0) {
		wcsncpy_s(out, count, L"Software\\Classes", _TRUNCATE);
		return;
	}
	wcsncpy_s(out, count, value, _TRUNCATE);
#else
	wcsncpy_s(out, count, L"Software\\Classes", _TRUNCATE);
#endif
}

STDAPI DllRegisterServer(void)
{
	wchar_t module[MAX_PATH];
	DWORD n = GetModuleFileNameW(g_hinst, module, MAX_PATH);
	if (n == 0 || n >= MAX_PATH)
		return HRESULT_FROM_WIN32(GetLastError());

	wchar_t root[256];
	VircamClassesRoot(root, 256);
	wchar_t path[512];
	swprintf_s(path, L"%s\\%s", root, kClsidKey);
	if (SetRegString(HKEY_CURRENT_USER, path, nullptr, kFriendlyName) != ERROR_SUCCESS)
		return E_FAIL;
	wchar_t inproc[600];
	swprintf_s(inproc, L"%s\\InprocServer32", path);
	if (SetRegString(HKEY_CURRENT_USER, inproc, nullptr, module) != ERROR_SUCCESS ||
	    SetRegString(HKEY_CURRENT_USER, inproc, L"ThreadingModel", L"Both") != ERROR_SUCCESS)
		return E_FAIL;

	wchar_t instance[700];
	swprintf_s(instance, L"%s\\%s", root, kCategoryKey);
	if (SetRegString(HKEY_CURRENT_USER, instance, L"CLSID", L"{7C4E2B1A-5D3F-4A96-9E2C-1B8F6D3A4E57}") != ERROR_SUCCESS ||
	    SetRegString(HKEY_CURRENT_USER, instance, L"FriendlyName", kFriendlyName) != ERROR_SUCCESS ||
	    SetRegValue(HKEY_CURRENT_USER, instance, L"FilterData", REG_BINARY, kFilterData,
	                (DWORD)sizeof(kFilterData)) != ERROR_SUCCESS)
		return E_FAIL;
	return S_OK;
}

STDAPI DllUnregisterServer(void)
{
	wchar_t root[256];
	VircamClassesRoot(root, 256);
	wchar_t path[700];
	swprintf_s(path, L"%s\\%s", root, kCategoryKey);
	RegDeleteTreeW(HKEY_CURRENT_USER, path);
	swprintf_s(path, L"%s\\%s", root, kClsidKey);
	RegDeleteTreeW(HKEY_CURRENT_USER, path);
	return S_OK;
}
