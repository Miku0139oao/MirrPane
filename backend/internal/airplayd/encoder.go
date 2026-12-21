package airplayd

import (
	"fmt"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// openH264Encoder opens the Media Foundation H.264 encoder for decoded
// pictures and reads its decoder configuration. The hardware encoder is tried
// first: it takes about 20 MB and has no lookahead delay, where the software
// encoder reserves several hundred megabytes and buffers sixteen pictures.
// Opening the GPU encoder takes about half a second, so callers open it off
// the frame path. gop is the longest distance between keyframes in frames; 0
// uses the encoder default of two seconds.
func openH264Encoder(width, height int, format int32, quality, gop int) (*decode.H264Encoder, *record.VideoConfig, error) {
	enc, err := decode.NewH264Encoder(decode.H264EncoderOptions{
		Width:     width,
		Height:    height,
		Format:    format,
		FrameRate: 60,
		Quality:   quality,
		GOP:       gop,
		Hardware:  true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("無法建立 H.264 編碼器：%w", err)
	}
	extra := enc.ExtraData()
	sps, pps := record.ExtractParameterSets(record.SplitAnnexB(extra))
	cfg, err := record.ConfigFromSPSPPS(sps, pps)
	if err != nil {
		enc.Close()
		return nil, nil, fmt.Errorf("無法讀取 H.264 編碼器設定：%w", err)
	}
	return enc, cfg, nil
}
