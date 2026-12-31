package strm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/klauspost/compress/zstd"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	zstdEncOnce sync.Once
	zstdEncoder *zstd.Encoder
	zstdDecOnce sync.Once
	zstdDecoder *zstd.Decoder
)

func getZstdEncoder() *zstd.Encoder {
	zstdEncOnce.Do(func() {
		// 单条 MediaStream JSON 仅数百字节~数 KB：采用单并发槽 + 32KB 窗口 + 低内存模式，
		// 避免 SpeedBetterCompression 默认大窗口与多核槽位永久锁死数十 MB 堆内存。
		zstdEncoder, _ = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedFastest),
			zstd.WithEncoderConcurrency(1),
			zstd.WithWindowSize(32<<10),
			zstd.WithLowerEncoderMem(true),
		)
	})
	return zstdEncoder
}

func getZstdDecoder() *zstd.Decoder {
	zstdDecOnce.Do(func() {
		zstdDecoder, _ = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true),
		)
	})
	return zstdDecoder
}

// CompressMediaStreams 将精简后的 []domain.MediaStream JSON 经 zstd 压缩（单条典型 <400B），
// 供写入数据库 strm_mediainfo_cache.media_streams_zst BLOB 列。
func CompressMediaStreams(streams []domain.MediaStream) ([]byte, error) {
	raw, err := json.Marshal(streams)
	if err != nil {
		return nil, err
	}
	enc := getZstdEncoder()
	return enc.EncodeAll(raw, make([]byte, 0, len(raw)/2)), nil
}

// DecompressMediaStreams 解压 strm_mediainfo_cache.media_streams_zst 还原为 []domain.MediaStream。
func DecompressMediaStreams(compressed []byte) ([]domain.MediaStream, error) {
	if len(compressed) == 0 {
		return nil, nil
	}
	dec := getZstdDecoder()
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, err
	}
	var streams []domain.MediaStream
	if err := json.Unmarshal(raw, &streams); err != nil {
		return nil, err
	}
	return streams, nil
}

// MediaKeyForRecord 严格按计划 4.2 规范构造 strm_mediainfo_cache.media_key：
// - 115 自有文件用 pick_code；
// - 分享直挂用 share:<share_code>:<remote_file_id>；
// - 其他支持 file_id 的网盘（如移动云盘 u139）用 file:<remote_file_id>；
// - 其他存储用 path_sha256。
func MediaKeyForRecord(rec *domain.StrmRecord) string {
	if rec == nil {
		return ""
	}
	if rec.PickCode != "" {
		return rec.PickCode
	}
	if rec.ShareCode != "" && rec.RemoteFileID != "" {
		return "share:" + rec.ShareCode + ":" + rec.RemoteFileID
	}
	if rec.RemoteFileID != "" {
		return "file:" + rec.RemoteFileID
	}
	src := rec.CloudPath
	if src == "" {
		src = rec.MediaRelPath
	}
	sum := sha256.Sum256([]byte(src))
	return "path_" + hex.EncodeToString(sum[:])
}

// ErrMediaInfoProbeBackoff 表示该条目因瞬时错误正处于内存退避冷却窗口内，本轮跳过避免狂扫上游。
var ErrMediaInfoProbeBackoff = errors.New("strm: MediaInfo 探测处于瞬时错误退避冷却窗口")

type probeBackoffEntry struct {
	until    time.Time
	attempts int
}

// MediaInfoProber 负责本地 5ms 提取视频媒体头与纯云端新增条目的 P2 后台限速探测补全。
type MediaInfoProber struct {
	Store                domain.StrmMetaStore
	CloudResolver        domain.CloudLinkResolver
	MediaInfoBin         string        // 默认自动查找 "mediainfo"
	FFprobeBin           string        // 默认自动查找 "ffprobe"
	ExportSidecarJSON    bool          // 可选同步导出同目录 -mediainfo.json
	ProbeTimeout         time.Duration // 默认 5s
	CloudHeadBytes       int64         // 云端探测拉取开头字节数，默认 4 MiB
	TransientBackoffBase time.Duration // 瞬时探测失败内存退避基准时长，默认 30s
	HTTPClient            *http.Client
	HTTPClientForStorage  func(ctx context.Context, storageSlug string) (*http.Client, error)
	StreamAuthRetryHook   func(ctx context.Context, storageSlug string, statusCode int) bool
	StreamAuthRetryHookEx func(ctx context.Context, storageSlug string, statusCode int, failedAuth string) bool
	Logger                *slog.Logger

	backoffMu    sync.Mutex
	probeBackoff map[string]probeBackoffEntry
}

// SetLogger 注入 MediaInfo 探测结构化日志记录器。
func (p *MediaInfoProber) SetLogger(l *slog.Logger) {
	if p != nil {
		p.Logger = l
	}
}

// MediaInfoBackfillSummary 汇总一次批量云端 MediaInfo 探测补全任务执行结果。
type MediaInfoBackfillSummary struct {
	Total     int    `json:"total"`
	Probed    int    `json:"probed"`
	Failed    int    `json:"failed"`
	LastError string `json:"last_error,omitempty"`
	SpanMs    int64  `json:"span_ms"`
}

func NewMediaInfoProber(store domain.StrmMetaStore, resolver domain.CloudLinkResolver) *MediaInfoProber {
	miBin, _ := exec.LookPath("mediainfo")
	ffBin, _ := exec.LookPath("ffprobe")
	return &MediaInfoProber{
		Store:          store,
		CloudResolver:  resolver,
		MediaInfoBin:   miBin,
		FFprobeBin:     ffBin,
		ProbeTimeout:   5 * time.Second,
		CloudHeadBytes: 4 * 1024 * 1024,
		HTTPClient:     &http.Client{Timeout: 15 * time.Second},
	}
}

// ProbeLocalAndPersist 本地整理上云时快速提取媒体头（支持非 ASCII 路径零拷贝硬链绕过 + ffprobe 降级 + 纯 Go 轻量容器头兜底），
// 压缩校验并写入 strm_mediainfo_cache，可选导出同目录 -mediainfo.json。
func (p *MediaInfoProber) ProbeLocalAndPersist(ctx context.Context, localVideoPath string, rec *domain.StrmRecord, sidecarTargetStrmPath string) (*domain.StrmMediaInfo, []byte, error) {
	startAt := time.Now()
	info, err := p.ProbeFile(ctx, localVideoPath)
	if err != nil {
		if p.Logger != nil {
			p.Logger.WarnContext(ctx, fmt.Sprintf("本地 MediaInfo 探测失败：%s", filepath.Base(localVideoPath)),
				"path", localVideoPath, "stage", "probe_local",
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		return nil, nil, err
	}
	if rec != nil {
		info.StorageSlug = normalizeRedirectStorageSlug(rec.StorageSlug)
		if info.StorageSlug == "" {
			info.StorageSlug = "u115"
		}
		info.MediaKey = MediaKeyForRecord(rec)
		info.MediaRelPath = rec.MediaRelPath
		info.PickCode = rec.PickCode
		if info.FileSize == 0 {
			info.FileSize = rec.FileSize
		}
	}
	if info.StorageSlug == "" {
		info.StorageSlug = "u115"
	}
	if info.MediaKey == "" {
		sum := sha256.Sum256([]byte(localVideoPath))
		info.MediaKey = "path_" + hex.EncodeToString(sum[:])
	}
	info.ProbedSource = "local_ingest"
	info.ProbeStatus = "ready"
	info.UpdatedAt = time.Now()

	zstBytes, err := CompressMediaStreams(info.Streams)
	if err != nil {
		if p.Logger != nil {
			p.Logger.WarnContext(ctx, fmt.Sprintf("压缩本地 MediaInfo 流信息失败：%s", filepath.Base(localVideoPath)),
				"path", localVideoPath, "stage", "compress",
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		return nil, nil, err
	}
	if p.Store != nil {
		if err := p.Store.UpsertStrmMediaInfo(ctx, info); err != nil {
			if p.Logger != nil {
				p.Logger.WarnContext(ctx, fmt.Sprintf("持久化本地 MediaInfo 失败：%s", filepath.Base(localVideoPath)),
					"path", localVideoPath, "media_key", info.MediaKey, "stage", "persist",
					"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
			return nil, nil, err
		}
	}
	if p.ExportSidecarJSON && sidecarTargetStrmPath != "" {
		_ = exportSidecarMediaInfoJSON(sidecarTargetStrmPath, info)
	}
	if p.Logger != nil {
		p.Logger.DebugContext(ctx, fmt.Sprintf("本地 MediaInfo 探测完成：%s", filepath.Base(localVideoPath)),
			"path", localVideoPath, "media_key", info.MediaKey, "container", info.Container,
			"video_range", info.VideoRange, "streams", len(info.Streams),
			"span_ms", time.Since(startAt).Milliseconds())
	}
	return info, zstBytes, nil
}

// ProbeFile 探测单个本地媒体文件（支持 mediainfo -> ffprobe -> 内置容器头快速解析三级降级）。
// 对纯文本 .strm 索引文件直接拒绝探测，严禁对其拉起 mediainfo/ffprobe 子进程或触发内部 URL 请求。
func (p *MediaInfoProber) ProbeFile(ctx context.Context, filePath string) (*domain.StrmMediaInfo, error) {
	info, _, err := p.probeFileDetail(ctx, filePath)
	return info, err
}

func (p *MediaInfoProber) probeFileDetail(ctx context.Context, filePath string) (info *domain.StrmMediaInfo, lightweight bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if strings.EqualFold(filepath.Ext(strings.TrimSpace(filePath)), ".strm") {
		return nil, false, fmt.Errorf("跳过 .strm 索引文件的流媒体探测: %s", filepath.Base(filePath))
	}
	fi, err := os.Stat(filePath)
	if err != nil {
		return nil, false, err
	}
	timeout := p.ProbeTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 1. 优先尝试 mediainfo --Output=JSON（含非 ASCII 路径零拷贝同盘硬链绕过）
	if p.MediaInfoBin != "" {
		info, perr := p.probeWithMediaInfo(probeCtx, filePath, fi.Size())
		if perr == nil && info != nil && len(info.Streams) > 0 {
			return info, false, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if probeCtx.Err() != nil {
			return nil, false, fmt.Errorf("mediainfo 探测超时: %w", probeCtx.Err())
		}
	}
	// 2. 降级 ffprobe
	if p.FFprobeBin != "" {
		info, perr := p.probeWithFFprobe(probeCtx, filePath, fi.Size())
		if perr == nil && info != nil && len(info.Streams) > 0 {
			return info, false, nil
		}
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if probeCtx.Err() != nil {
			return nil, false, fmt.Errorf("ffprobe 探测超时: %w", probeCtx.Err())
		}
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if probeCtx.Err() != nil {
		return nil, false, probeCtx.Err()
	}
	// 3. 轻量纯 Go 容器头兜底（MKV/EBML、MP4/ISOBMFF、TS），确保测试或最小容器环境也能毫秒级产出结构
	lwInfo, lwErr := probeLightweightHeader(filePath, fi.Size())
	return lwInfo, lwErr == nil, lwErr
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}

// withASCIIHardlink 若路径含非 ASCII 字符，在同目录创建零拷贝 ASCII 硬链接，规避部分环境下 mediainfo 编码缺陷。
func withASCIIHardlink(origPath string) (probePath string, cleanup func()) {
	if !hasNonASCII(origPath) {
		return origPath, func() {}
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	ext := filepath.Ext(origPath)
	if hasNonASCII(ext) {
		ext = ".bin"
	}
	linkPath := filepath.Join(filepath.Dir(origPath), ".mp_probe_"+hex.EncodeToString(rnd)+ext)
	if err := os.Link(origPath, linkPath); err != nil {
		return origPath, func() {}
	}
	return linkPath, func() { _ = os.Remove(linkPath) }
}

func (p *MediaInfoProber) probeWithMediaInfo(ctx context.Context, filePath string, fileSize int64) (*domain.StrmMediaInfo, error) {
	target, cleanup := withASCIIHardlink(filePath)
	defer cleanup()

	cmd := exec.CommandContext(ctx, p.MediaInfoBin, "--Output=JSON", target)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return ParseMediaInfoJSON(out, filePath, fileSize)
}

// ParseMediaInfoJSON 解析 `mediainfo --Output=JSON` 输出为精简 domain.StrmMediaInfo。
func ParseMediaInfoJSON(raw []byte, filePath string, fileSize int64) (*domain.StrmMediaInfo, error) {
	var doc struct {
		Media struct {
			Track []map[string]any `json:"track"`
		} `json:"media"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	info := &domain.StrmMediaInfo{
		FileSize:   fileSize,
		Container:  strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), "."),
		VideoRange: "SDR",
	}
	idx := 0
	resolveStreamIdx := func(tr map[string]any) int {
		if raw := strings.TrimSpace(strField(tr, "StreamOrder")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
				if n >= idx {
					idx = n + 1
				}
				return n
			}
		}
		cur := idx
		idx++
		return cur
	}
	for _, tr := range doc.Media.Track {
		tType := strField(tr, "@type")
		switch tType {
		case "General", "Menu":
			if tType == "General" {
				if fmtStr := strings.ToLower(strField(tr, "Format")); fmtStr != "" {
					info.Container = normalizeContainer(fmtStr, info.Container)
				}
				if sz := int64Field(tr, "FileSize"); sz > 0 {
					info.FileSize = sz
				}
				if dur := floatField(tr, "Duration"); dur > 0 {
					info.RuntimeTicks = int64(dur * 10_000_000)
				}
			}
		case "Video":
			sIdx := resolveStreamIdx(tr)
			vr, dvp, dvProfileNum := detectMediaInfoHDR(tr)
			info.VideoRange = vr
			if dvp != "" {
				info.DVProfile = dvp
			}
			codec := normalizeCodec(strField(tr, "Format"))
			vrBase, vrType := domain.SplitVideoRangeAndType(vr)
			stream := domain.MediaStream{
				Index:          sIdx,
				Type:           "Video",
				Codec:          codec,
				Width:          int(int64Field(tr, "Width")),
				Height:         int(int64Field(tr, "Height")),
				BitRate:        int64Field(tr, "BitRate"),
				BitDepth:       int(int64Field(tr, "BitDepth")),
				Profile:        strField(tr, "Format_Profile"),
				VideoRange:     vrBase,
				VideoRangeType: vrType,
				DVProfile:      dvProfileNum,
				IsDefault:      strings.EqualFold(strField(tr, "Default"), "Yes"),
			}
			domain.EnrichMediaStreamDisplay(&stream)
			info.Streams = append(info.Streams, stream)
		case "Audio":
			sIdx := resolveStreamIdx(tr)
			ch := int(int64Field(tr, "Channels"))
			chLayout := strField(tr, "ChannelLayout")
			if chLayout == "" {
				chLayout = strField(tr, "Channels_Original")
			}
			stream := domain.MediaStream{
				Index:         sIdx,
				Type:          "Audio",
				Codec:         normalizeCodec(strField(tr, "Format")),
				Language:      strField(tr, "Language"),
				Title:         strField(tr, "Title"),
				Channels:      ch,
				ChannelLayout: chLayout,
				SampleRate:    int(int64Field(tr, "SamplingRate")),
				BitRate:       int64Field(tr, "BitRate"),
				IsDefault:     strings.EqualFold(strField(tr, "Default"), "Yes"),
			}
			domain.EnrichMediaStreamDisplay(&stream)
			info.Streams = append(info.Streams, stream)
		case "Text":
			sIdx := resolveStreamIdx(tr)
			subTitle := strField(tr, "Title")
			subHI := strings.EqualFold(strField(tr, "HearingImpaired"), "Yes") ||
				strings.Contains(strings.ToLower(subTitle), "sdh")
			stream := domain.MediaStream{
				Index:             sIdx,
				Type:              "Subtitle",
				Codec:             normalizeCodec(strField(tr, "Format")),
				Language:          strField(tr, "Language"),
				Title:             subTitle,
				IsDefault:         strings.EqualFold(strField(tr, "Default"), "Yes"),
				IsForced:          strings.EqualFold(strField(tr, "Forced"), "Yes"),
				IsHearingImpaired: subHI,
			}
			domain.EnrichMediaStreamDisplay(&stream)
			info.Streams = append(info.Streams, stream)
		default:
			// BUG-142：保留容器中 Other/Data/Image 等非主媒体流的原始编号递增，确保与 FFprobe stream.index 一致
			_ = resolveStreamIdx(tr)
		}
	}
	return info, nil
}

func (p *MediaInfoProber) probeWithFFprobe(ctx context.Context, filePath string, fileSize int64) (*domain.StrmMediaInfo, error) {
	cmd := exec.CommandContext(ctx, p.FFprobeBin, "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", filePath)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return ParseFFprobeJSON(out, filePath, fileSize)
}

// ParseFFprobeJSON 解析 ffprobe JSON 输出为精简 domain.StrmMediaInfo。
func ParseFFprobeJSON(raw []byte, filePath string, fileSize int64) (*domain.StrmMediaInfo, error) {
	var doc struct {
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
			Size       string `json:"size"`
		} `json:"format"`
		Streams []struct {
			Index            int               `json:"index"`
			CodecType        string            `json:"codec_type"`
			CodecName        string            `json:"codec_name"`
			Profile          string            `json:"profile"`
			Width            int               `json:"width"`
			Height           int               `json:"height"`
			BitRate          string            `json:"bit_rate"`
			PixFmt           string            `json:"pix_fmt"`
			BitsPerRawSample string            `json:"bits_per_raw_sample"`
			Channels         int               `json:"channels"`
			ChannelLayout    string            `json:"channel_layout"`
			SampleRate       string            `json:"sample_rate"`
			ColorTransfer    string            `json:"color_transfer"`
			ColorPrimaries   string            `json:"color_primaries"`
			Tags             map[string]string `json:"tags"`
			Disposition      map[string]int    `json:"disposition"`
			SideDataList     []map[string]any  `json:"side_data_list"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	info := &domain.StrmMediaInfo{
		FileSize:   fileSize,
		Container:  normalizeContainer(doc.Format.FormatName, strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")),
		VideoRange: "SDR",
	}
	if sz, err := strconv.ParseInt(doc.Format.Size, 10, 64); err == nil && sz > 0 {
		info.FileSize = sz
	}
	if dur, err := strconv.ParseFloat(doc.Format.Duration, 64); err == nil && dur > 0 {
		info.RuntimeTicks = int64(dur * 10_000_000)
	}
	for _, s := range doc.Streams {
		switch s.CodecType {
		case "video":
			vr := "SDR"
			dvp := ""
			dvNum := 0
			for _, sd := range s.SideDataList {
				st := strings.ToLower(strField(sd, "side_data_type"))
				if strings.Contains(st, "dovi") {
					vr = "DoVi"
					dvNum = int(int64Field(sd, "dv_profile"))
					if dvNum > 0 {
						dvp = fmt.Sprintf("DVP%d", dvNum)
					}
				} else if strings.Contains(st, "hdr10+") && vr == "SDR" {
					vr = "HDR10+"
				}
			}
			if vr == "SDR" {
				if strings.EqualFold(s.ColorTransfer, "smpte2084") {
					vr = "HDR10"
				} else if strings.EqualFold(s.ColorTransfer, "arib-std-b67") {
					vr = "HLG"
				}
			}
			info.VideoRange = vr
			if dvp != "" {
				info.DVProfile = dvp
			}
			br, _ := strconv.ParseInt(s.BitRate, 10, 64)
			bitDepth := inferFFprobeBitDepth(s.BitsPerRawSample, s.PixFmt)
			vrBase, vrType := domain.SplitVideoRangeAndType(vr)
			vs := domain.MediaStream{
				Index:          s.Index,
				Type:           "Video",
				Codec:          normalizeCodec(s.CodecName),
				Profile:        s.Profile,
				Width:          s.Width,
				Height:         s.Height,
				BitRate:        br,
				BitDepth:       bitDepth,
				VideoRange:     vrBase,
				VideoRangeType: vrType,
				DVProfile:      dvNum,
				IsDefault:      s.Disposition["default"] == 1,
			}
			domain.EnrichMediaStreamDisplay(&vs)
			info.Streams = append(info.Streams, vs)
		case "audio":
			br, _ := strconv.ParseInt(s.BitRate, 10, 64)
			sr, _ := strconv.Atoi(s.SampleRate)
			as := domain.MediaStream{
				Index:         s.Index,
				Type:          "Audio",
				Codec:         normalizeCodec(s.CodecName),
				Language:      s.Tags["language"],
				Title:         s.Tags["title"],
				Channels:      s.Channels,
				ChannelLayout: s.ChannelLayout,
				SampleRate:    sr,
				BitRate:       br,
				IsDefault:     s.Disposition["default"] == 1,
			}
			domain.EnrichMediaStreamDisplay(&as)
			info.Streams = append(info.Streams, as)
		case "subtitle":
			subTitle := s.Tags["title"]
			ss := domain.MediaStream{
				Index:             s.Index,
				Type:              "Subtitle",
				Codec:             normalizeCodec(s.CodecName),
				Language:          s.Tags["language"],
				Title:             subTitle,
				IsDefault:         s.Disposition["default"] == 1,
				IsForced:          s.Disposition["forced"] == 1,
				IsHearingImpaired: s.Disposition["hearing_impaired"] == 1 || strings.Contains(strings.ToLower(subTitle), "sdh"),
			}
			domain.EnrichMediaStreamDisplay(&ss)
			info.Streams = append(info.Streams, ss)
		}
	}
	return info, nil
}

func inferFFprobeBitDepth(bitsPerRawSample, pixFmt string) int {
	if n, err := strconv.Atoi(strings.TrimSpace(bitsPerRawSample)); err == nil && n > 0 {
		return n
	}
	pf := strings.ToLower(strings.TrimSpace(pixFmt))
	switch {
	case strings.Contains(pf, "16le"), strings.Contains(pf, "16be"), strings.HasSuffix(pf, "16"):
		return 16
	case strings.Contains(pf, "12le"), strings.Contains(pf, "12be"), strings.HasSuffix(pf, "12"):
		return 12
	case strings.Contains(pf, "10le"), strings.Contains(pf, "10be"), strings.HasSuffix(pf, "10"):
		return 10
	case strings.HasPrefix(pf, "yuv"), strings.HasPrefix(pf, "nv12"), strings.HasPrefix(pf, "rgb"), strings.HasPrefix(pf, "bgr"):
		return 8
	default:
		return 0
	}
}

// isPlainASCIIPayload 判断采样头部是否完全由可打印 ASCII 及常见空白字符组成，
// 防止首字节恰好为 'G' (0x47) 的纯英文文本（如 "GET /..."）被误判为单包 MPEG-TS 流。
func isPlainASCIIPayload(hdr []byte) bool {
	if len(hdr) == 0 {
		return false
	}
	for _, b := range hdr {
		if (b >= 0x20 && b <= 0x7E) || b == '\r' || b == '\n' || b == '\t' {
			continue
		}
		return false
	}
	return true
}

var asfHeaderMagic = []byte{
	0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11,
	0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C,
}

// detectVideoContainerMagic 识别常见视频容器魔数头（MKV / WebM / MP4 / MPEG-TS / AVI / FLV / ASF）。
func detectVideoContainerMagic(hdr []byte) string {
	switch {
	case len(hdr) >= 4 && hdr[0] == 0x1A && hdr[1] == 0x45 && hdr[2] == 0xDF && hdr[3] == 0xA3:
		if bytes.Contains(hdr, []byte("webm")) {
			return "webm"
		}
		return "mkv"
	case len(hdr) >= 8 && string(hdr[4:8]) == "ftyp":
		return "mp4"
	case len(hdr) >= 1 && hdr[0] == 0x47 && (len(hdr) < 189 || hdr[188] == 0x47) && !isPlainASCIIPayload(hdr):
		return "ts"
	case len(hdr) >= 12 && string(hdr[0:4]) == "RIFF" && string(hdr[8:12]) == "AVI ":
		return "avi"
	case len(hdr) >= 4 && string(hdr[0:3]) == "FLV":
		return "flv"
	case len(hdr) >= len(asfHeaderMagic) && bytes.Equal(hdr[:len(asfHeaderMagic)], asfHeaderMagic):
		return "asf"
	default:
		return ""
	}
}

// cloudProbeDiag 保存云端 Range 探测的脱敏诊断摘要（严禁记录直链 URL 或签名参数）。
type cloudProbeDiag struct {
	HTTPStatus   int
	ContentType  string
	ContentRange string
	BytesRead    int64
	HeadHex      string
}

func sanitizeDiagHeaderValue(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7F {
			return ' '
		}
		return r
	}, v)
	v = strings.TrimSpace(v)
	// 防御性拦截可能夹带 URL 或查询参数的异常头值
	lower := strings.ToLower(v)
	if idx := strings.Index(lower, "http://"); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	} else if idx := strings.Index(lower, "https://"); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	if idx := strings.IndexByte(v, '?'); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	const maxLen = 80
	if len(v) > maxLen {
		v = v[:maxLen]
	}
	return v
}

func buildCloudProbeDiag(status int, contentType, contentRange string, bytesRead int64, sample []byte) cloudProbeDiag {
	headLen := len(sample)
	if headLen > 16 {
		headLen = 16
	}
	headHex := ""
	if headLen > 0 {
		headHex = hex.EncodeToString(sample[:headLen])
	}
	return cloudProbeDiag{
		HTTPStatus:   status,
		ContentType:  sanitizeDiagHeaderValue(contentType),
		ContentRange: sanitizeDiagHeaderValue(contentRange),
		BytesRead:    bytesRead,
		HeadHex:      headHex,
	}
}

func (d cloudProbeDiag) summary() string {
	parts := make([]string, 0, 5)
	if d.HTTPStatus > 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", d.HTTPStatus))
	}
	if d.ContentType != "" {
		parts = append(parts, "content_type="+d.ContentType)
	}
	if d.ContentRange != "" {
		parts = append(parts, "content_range="+d.ContentRange)
	}
	parts = append(parts, fmt.Sprintf("bytes_read=%d", d.BytesRead))
	if d.HeadHex != "" {
		parts = append(parts, "head_hex="+d.HeadHex)
	}
	return strings.Join(parts, ", ")
}

func (d cloudProbeDiag) logAttrs() []any {
	attrs := []any{
		"http_status", d.HTTPStatus,
		"bytes_read", d.BytesRead,
	}
	if d.ContentType != "" {
		attrs = append(attrs, "content_type", d.ContentType)
	}
	if d.ContentRange != "" {
		attrs = append(attrs, "content_range", d.ContentRange)
	}
	if d.HeadHex != "" {
		attrs = append(attrs, "head_hex", d.HeadHex)
	}
	return attrs
}

// isZeroFilledHeader 判断采样首段是否为全零填充：
// 读取到非空数据且检查范围（首 64 字节，不足 64 字节则全部字节）全为 0x00 即判定为首段全零。
func isZeroFilledHeader(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	checkLen := len(sample)
	if checkLen > 64 {
		checkLen = 64
	}
	for i := 0; i < checkLen; i++ {
		if sample[i] != 0x00 {
			return false
		}
	}
	return true
}

func isNonVideoContentType(ct string) bool {
	mimeType := strings.ToLower(strings.TrimSpace(ct))
	if semi := strings.IndexByte(mimeType, ';'); semi >= 0 {
		mimeType = strings.TrimSpace(mimeType[:semi])
	}
	switch mimeType {
	case "text/html", "application/json", "text/plain", "application/xml", "text/xml", "application/xhtml+xml", "application/problem+json":
		return true
	}
	return strings.HasSuffix(mimeType, "+json") || strings.HasSuffix(mimeType, "+xml")
}

func looksLikeNonVideoPayload(sample []byte) bool {
	trimmed := bytes.TrimPrefix(sample, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimLeft(trimmed, " \t\r\n")
	if len(trimmed) == 0 {
		return false
	}
	prefixLen := len(trimmed)
	if prefixLen > 64 {
		prefixLen = 64
	}
	lowerPrefix := strings.ToLower(string(trimmed[:prefixLen]))
	for _, sig := range []string{"<!doctype", "<html", "<?xml", "<error", "<head", "<body", `{"`, `[{`} {
		if strings.HasPrefix(lowerPrefix, sig) {
			return true
		}
	}
	inspectLen := len(trimmed)
	if inspectLen > 256 {
		inspectLen = 256
	}
	if trimmed[0] == '{' && bytes.Contains(trimmed[:inspectLen], []byte(`":`)) {
		return true
	}
	return false
}

// sanitizeProbeHTTPError 剥离 net/http 返回的 *url.Error 中包含的直链 URL 与签名查询参数，
// 同时使用 %w 保留底层错误链（如 net.Error / context.DeadlineExceeded / io.EOF）以便瞬时错误分类。
func sanitizeProbeHTTPError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return fmt.Errorf("云端探测请求失败(%s): %w", urlErr.Op, urlErr.Err)
	}
	return err
}

func readFilePrefix(filePath string, maxBytes int) ([]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, readErr
	}
	return buf[:n], nil
}

// probeLightweightHeader 纯 Go 毫秒级容器魔数检测（MKV / WebM / MP4 / MPEG-TS / AVI / FLV / ASF），
// 仅在匹配真实视频容器魔数头时返回探测结果，绝不对非视频或损坏伪装文件硬编码兜底。
func probeLightweightHeader(filePath string, fileSize int64) (*domain.StrmMediaInfo, error) {
	hdr, err := readFilePrefix(filePath, 256)
	if err != nil {
		return nil, err
	}

	container := detectVideoContainerMagic(hdr)
	if container == "" {
		return nil, errors.New("未识别到有效的视频容器魔数头")
	}

	codec := ""
	switch {
	case bytes.Contains(hdr, []byte("avc1")) || bytes.Contains(hdr, []byte("V_MPEG4/ISO/AVC")):
		codec = "h264"
	case bytes.Contains(hdr, []byte("hvc1")) || bytes.Contains(hdr, []byte("hev1")) ||
		bytes.Contains(hdr, []byte("dvh1")) || bytes.Contains(hdr, []byte("dvhe")) ||
		bytes.Contains(hdr, []byte("V_MPEGH/ISO/HEVC")):
		codec = "hevc"
	case bytes.Contains(hdr, []byte("av01")) || bytes.Contains(hdr, []byte("V_AV1")):
		codec = "av1"
	case bytes.Contains(hdr, []byte("vp09")) || bytes.Contains(hdr, []byte("V_VP9")):
		codec = "vp9"
	}

	return &domain.StrmMediaInfo{
		FileSize:   fileSize,
		Container:  container,
		VideoRange: "SDR",
		Streams: []domain.MediaStream{
			{Index: 0, Type: "Video", Codec: codec, VideoRange: "SDR", IsDefault: true},
		},
	}, nil
}

// BackfillCloudMediaInfo 对纯云端（LifeEvent / ShareMount）新增条目以 P2 低优限速拉取开头少量字节做探测并持久化。
func (p *MediaInfoProber) BackfillCloudMediaInfo(ctx context.Context, rec *domain.StrmRecord) (*domain.StrmMediaInfo, error) {
	return p.backfillCloudMediaInfo(ctx, rec, true)
}

// BackfillBatch 批量执行云端 MediaInfo 探测补全，统一输出任务开始与完成/异常汇总日志（避免单条高频刷屏）。
func (p *MediaInfoProber) BackfillBatch(ctx context.Context, records []domain.StrmRecord) MediaInfoBackfillSummary {
	startAt := time.Now()
	summary := MediaInfoBackfillSummary{Total: len(records)}
	if len(records) == 0 {
		return summary
	}
	if p.Logger != nil {
		p.Logger.InfoContext(ctx, fmt.Sprintf("开始批量 MediaInfo 探测补全任务（待探测 %d 条）", len(records)),
			"total", len(records))
	}
	const maxDetailWarn = 3
	for i := range records {
		if ctx.Err() != nil {
			summary.LastError = ctx.Err().Error()
			break
		}
		rec := records[i]
		if p.IsInProbeBackoff(&rec) {
			continue
		}
		// 前 3 条失败输出详细 WARN 原因，后续失败汇总到批次结尾防止刷屏
		logDetailWarn := summary.Failed < maxDetailWarn
		if _, err := p.backfillCloudMediaInfo(ctx, &rec, logDetailWarn); err != nil {
			if errors.Is(err, ErrMediaInfoProbeBackoff) {
				continue
			}
			summary.Failed++
			summary.LastError = err.Error()
			continue
		}
		summary.Probed++
	}
	summary.SpanMs = time.Since(startAt).Milliseconds()
	if p.Logger != nil {
		attrs := []any{
			"total", summary.Total,
			"probed", summary.Probed,
			"failed", summary.Failed,
			"span_ms", summary.SpanMs,
		}
		if summary.LastError != "" {
			attrs = append(attrs, "last_error", summary.LastError)
		}
		if summary.Failed > 0 || ctx.Err() != nil {
			p.Logger.WarnContext(ctx, fmt.Sprintf("批量 MediaInfo 探测补全结束（含失败）：成功 %d / 失败 %d / 共 %d 条（耗时 %dms）",
				summary.Probed, summary.Failed, summary.Total, summary.SpanMs), attrs...)
		} else {
			p.Logger.InfoContext(ctx, fmt.Sprintf("批量 MediaInfo 探测补全完成：成功 %d / 共 %d 条（耗时 %dms）",
				summary.Probed, summary.Total, summary.SpanMs), attrs...)
		}
	}
	return summary
}

func (p *MediaInfoProber) backfillCloudMediaInfo(ctx context.Context, rec *domain.StrmRecord, logFailWarn bool) (*domain.StrmMediaInfo, error) {
	startAt := time.Now()
	if rec == nil || p.CloudResolver == nil {
		return nil, errors.New("strm: 缺少 STRM 记录或 CloudLinkResolver")
	}
	if p.IsInProbeBackoff(rec) {
		return nil, ErrMediaInfoProbeBackoff
	}
	failWithDiag := func(stage string, err error, diag *cloudProbeDiag) (*domain.StrmMediaInfo, error) {
		p.recordProbeFailure(ctx, rec, err)
		if logFailWarn && p.Logger != nil {
			attrs := []any{
				"storage", rec.StorageSlug,
				"media_rel_path", rec.MediaRelPath,
				"pick_code", rec.PickCode,
				"stage", stage,
				"span_ms", time.Since(startAt).Milliseconds(),
				"error", err.Error(),
			}
			if diag != nil {
				attrs = append(attrs, diag.logAttrs()...)
			}
			p.Logger.WarnContext(ctx, fmt.Sprintf("MediaInfo 云端探测失败（%s）：%s", stage, filepath.Base(rec.MediaRelPath)), attrs...)
		}
		return nil, err
	}
	fail := func(stage string, err error) (*domain.StrmMediaInfo, error) {
		return failWithDiag(stage, err, nil)
	}
	normStorage := normalizeRedirectStorageSlug(rec.StorageSlug)
	resolveLink := func(forceRefresh bool) (*domain.CloudDirectLink, error) {
		return p.CloudResolver.ResolveDirectLink(ctx, domain.CloudLinkRequest{
			StorageSlug:      rec.StorageSlug,
			PickCode:         rec.PickCode,
			CloudPath:        rec.CloudPath,
			ShareCode:        rec.ShareCode,
			ShareReceiveCode: rec.ShareReceiveCode,
			RemoteFileID:     rec.RemoteFileID,
			ForceRefresh:     forceRefresh,
			Priority:         domain.QoSP2Backfill,
		})
	}
	link, err := resolveLink(false)
	if err != nil {
		return fail("resolve_link", sanitizeProbeHTTPError(err))
	}

	probeHTTPClient := p.HTTPClient
	if p.HTTPClientForStorage != nil {
		customCli, cerr := p.HTTPClientForStorage(ctx, normStorage)
		if cerr != nil {
			return fail("proxy_client", cerr)
		}
		if customCli != nil {
			probeHTTPClient = customCli
		}
	}
	if probeHTTPClient == nil {
		probeHTTPClient = &http.Client{Timeout: 15 * time.Second}
	}

	headBytes := p.CloudHeadBytes
	if headBytes <= 0 {
		headBytes = 4 * 1024 * 1024
	}
	const fastProbeBytes int64 = 256 * 1024
	authRetried := false
	fetchRangeToTemp := func(limit int64) (tmpPath string, diag cloudProbeDiag, errStage string, err error) {
		for {
			req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
			if rerr != nil {
				return "", cloudProbeDiag{}, "build_request", errors.New("构造云端探测请求失败")
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", limit-1))
			for k, v := range link.Headers {
				req.Header.Set(k, v)
			}
			resp, derr := probeHTTPClient.Do(req)
			if derr != nil {
				return "", cloudProbeDiag{}, "download_head", sanitizeProbeHTTPError(derr)
			}
			// GD-18：探测首包遇 401/403 时，触发认证刷新或 Service Account 轮换并带 ForceRefresh 重解析直链重试 1 次
			if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) &&
				!authRetried && (p.StreamAuthRetryHookEx != nil || p.StreamAuthRetryHook != nil) {
				statusCode := resp.StatusCode
				failedAuth := ""
				if link != nil && link.Headers != nil {
					failedAuth = link.Headers["Authorization"]
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				authRetried = true
				retryOK := false
				if p.StreamAuthRetryHookEx != nil {
					retryOK = p.StreamAuthRetryHookEx(ctx, normStorage, statusCode, failedAuth)
				} else {
					retryOK = p.StreamAuthRetryHook(ctx, normStorage, statusCode)
				}
				if retryOK {
					if refreshed, rerr := resolveLink(true); rerr == nil && refreshed != nil {
						link = refreshed
						continue
					}
				}
				httpDiag := buildCloudProbeDiag(statusCode, "", "", 0, nil)
				return "", httpDiag, "http_status", fmt.Errorf("云端探测 HTTP %d", statusCode)
			}
			defer resp.Body.Close()
			respContentType := resp.Header.Get("Content-Type")
			respContentRange := resp.Header.Get("Content-Range")
			if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
				if headReq, herr := http.NewRequestWithContext(ctx, http.MethodHead, link.URL, nil); herr == nil {
					for k, v := range link.Headers {
						headReq.Header.Set(k, v)
					}
					if headResp, herr := probeHTTPClient.Do(headReq); herr == nil {
						headStatus := headResp.StatusCode
						cl := headResp.ContentLength
						_ = headResp.Body.Close()
						if headStatus == http.StatusOK && cl == 0 {
							expectedSize := link.FileSize
							if expectedSize <= 0 {
								expectedSize = rec.FileSize
							}
							if expectedSize > 0 {
								return "", cloudProbeDiag{}, "empty_cloud_file", fmt.Errorf("云端实际文件为空（0 字节，元数据仍为 %s，可能已损坏或被网盘屏蔽）", formatProbeBytes(expectedSize))
							}
							return "", cloudProbeDiag{}, "empty_cloud_file", errors.New("云端文件为空（0 字节，可能已损坏或被网盘屏蔽）")
						}
						if headStatus != http.StatusOK {
							return "", cloudProbeDiag{}, "http_status", fmt.Errorf("云端探测 HTTP 416（HEAD 校验返回 HTTP %d）", headStatus)
						}
					}
				}
				return "", cloudProbeDiag{}, "http_status", errors.New("云端探测 HTTP 416（文件大小异常或不支持 Range 读取）")
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				httpDiag := buildCloudProbeDiag(resp.StatusCode, respContentType, respContentRange, 0, nil)
				return "", httpDiag, "http_status", fmt.Errorf("云端探测 HTTP %d", resp.StatusCode)
			}

			tmpExt := filepath.Ext(rec.MediaRelPath)
			if strings.EqualFold(tmpExt, ".strm") {
				tmpExt = ".bin"
			}
			tmp, cerr := os.CreateTemp("", "mp-cloud-probe-*"+tmpExt)
			if cerr != nil {
				return "", cloudProbeDiag{}, "create_temp", cerr
			}
			pPath := tmp.Name()
			written, cerr := io.Copy(tmp, io.LimitReader(resp.Body, limit))
			_ = tmp.Close()
			if cerr != nil {
				_ = os.Remove(pPath)
				return "", cloudProbeDiag{}, "read_head", sanitizeProbeHTTPError(cerr)
			}

			sample, sampleErr := readFilePrefix(pPath, 4096)
			if sampleErr != nil {
				_ = os.Remove(pPath)
				return "", cloudProbeDiag{}, "read_head", sampleErr
			}
			d := buildCloudProbeDiag(resp.StatusCode, respContentType, respContentRange, written, sample)
			if written == 0 {
				_ = os.Remove(pPath)
				return "", d, "empty_cloud_file", fmt.Errorf("云端返回空响应体（0 字节，可能已损坏或被网盘屏蔽） [%s]", d.summary())
			}
			if isZeroFilledHeader(sample) {
				_ = os.Remove(pPath)
				return "", d, "zero_filled_header", fmt.Errorf("远端文件首段全为零字节（疑似未下载完整、稀疏预分配或源文件头部损坏） [%s]", d.summary())
			}
			if (isNonVideoContentType(d.ContentType) && detectVideoContainerMagic(sample) == "") || looksLikeNonVideoPayload(sample) {
				_ = os.Remove(pPath)
				return "", d, "non_video_response", fmt.Errorf("远端返回非视频响应体（疑似直链失效、风控拦截或 CDN 错误页） [%s]", d.summary())
			}
			return pPath, d, "", nil
		}
	}

	// 两段式最小 Range 探测：优先拉取首 256 KiB（90%+ faststart MP4/MKV 可一次完整解析，流量降 93%）；
	// CK-01: 若存在外部 mediainfo/ffprobe 但首 256 KiB 仅落入轻量魔数兜底（头部截断未能解出真实流/分辨率/时长），
	// 或直接解析失败，且尚未读完整个文件时，强制扩容至 headBytes（默认 4 MiB）重探。
	hasExternalProber := p.MediaInfoBin != "" || p.FFprobeBin != ""
	firstLimit := headBytes
	if headBytes > fastProbeBytes {
		firstLimit = fastProbeBytes
	}
	tmpPath, diag, stage, fetchErr := fetchRangeToTemp(firstLimit)
	if fetchErr != nil {
		if diag.HTTPStatus > 0 || diag.BytesRead > 0 {
			return failWithDiag(stage, fetchErr, &diag)
		}
		return fail(stage, fetchErr)
	}
	info, lightweight, err := p.probeFileDetail(ctx, tmpPath)
	_ = os.Remove(tmpPath)
	needExpand := err != nil || (lightweight && hasExternalProber)
	if needExpand && firstLimit < headBytes && diag.BytesRead >= firstLimit {
		tmpPath2, diag2, stage2, fetchErr2 := fetchRangeToTemp(headBytes)
		if fetchErr2 != nil {
			if diag2.HTTPStatus > 0 || diag2.BytesRead > 0 {
				return failWithDiag(stage2, fetchErr2, &diag2)
			}
			return fail(stage2, fetchErr2)
		}
		info, lightweight, err = p.probeFileDetail(ctx, tmpPath2)
		_ = os.Remove(tmpPath2)
		diag = diag2
	}
	if err != nil {
		return failWithDiag("probe_file", fmt.Errorf("%w [%s]", err, diag.summary()), &diag)
	}
	_ = lightweight
	info.StorageSlug = normalizeRedirectStorageSlug(rec.StorageSlug)
	if info.StorageSlug == "" {
		info.StorageSlug = "u115"
	}
	info.MediaKey = MediaKeyForRecord(rec)
	info.MediaRelPath = rec.MediaRelPath
	info.PickCode = rec.PickCode
	if rec.FileSize > 0 {
		info.FileSize = rec.FileSize
	} else if link.FileSize > 0 {
		info.FileSize = link.FileSize
	}
	info.ProbedSource = "cloud_head"
	info.ProbeStatus = "ready"
	info.LastError = ""
	info.UpdatedAt = time.Now()

	if p.Store != nil {
		if err := p.Store.UpsertStrmMediaInfo(ctx, info); err != nil {
			return fail("persist", err)
		}
	}
	p.clearProbeBackoff(rec)
	if p.Logger != nil {
		p.Logger.DebugContext(ctx, fmt.Sprintf("MediaInfo 云端探测完成：%s", filepath.Base(rec.MediaRelPath)),
			"storage", rec.StorageSlug,
			"media_rel_path", rec.MediaRelPath,
			"pick_code", rec.PickCode,
			"container", info.Container,
			"video_range", info.VideoRange,
			"streams", len(info.Streams),
			"span_ms", time.Since(startAt).Milliseconds(),
		)
	}
	return info, nil
}

func (p *MediaInfoProber) backoffKey(rec *domain.StrmRecord) string {
	if rec == nil {
		return ""
	}
	mk := MediaKeyForRecord(rec)
	if mk == "" {
		return ""
	}
	return normalizeRedirectStorageSlug(rec.StorageSlug) + ":" + mk
}

// IsInProbeBackoff 判断指定 STRM 记录是否正处于瞬时错误内存退避冷却窗口内，避免同轮死循环狂扫上游。
func (p *MediaInfoProber) IsInProbeBackoff(rec *domain.StrmRecord) bool {
	if p == nil || rec == nil {
		return false
	}
	key := p.backoffKey(rec)
	if key == "" {
		return false
	}
	now := time.Now()
	p.backoffMu.Lock()
	defer p.backoffMu.Unlock()
	if p.probeBackoff == nil {
		return false
	}
	ent, ok := p.probeBackoff[key]
	if !ok {
		return false
	}
	if now.Before(ent.until) {
		return true
	}
	return false
}

func (p *MediaInfoProber) recordProbeBackoff(rec *domain.StrmRecord) {
	if p == nil || rec == nil {
		return
	}
	key := p.backoffKey(rec)
	if key == "" {
		return
	}
	base := p.TransientBackoffBase
	if base <= 0 {
		base = 30 * time.Second
	}
	p.backoffMu.Lock()
	defer p.backoffMu.Unlock()
	if p.probeBackoff == nil {
		p.probeBackoff = make(map[string]probeBackoffEntry)
	}
	ent := p.probeBackoff[key]
	ent.attempts++
	shift := ent.attempts - 1
	if shift > 5 {
		shift = 5
	}
	delay := base << shift
	const maxDelay = 15 * time.Minute
	if delay > maxDelay {
		delay = maxDelay
	}
	ent.until = time.Now().Add(delay)
	p.probeBackoff[key] = ent
}

// ClearProbeBackoff 清除指定 STRM 记录的内存退避窗口，供人工显式触发单条重探时无阻执行。
func (p *MediaInfoProber) ClearProbeBackoff(rec *domain.StrmRecord) {
	p.clearProbeBackoff(rec)
}

func (p *MediaInfoProber) clearProbeBackoff(rec *domain.StrmRecord) {
	if p == nil || rec == nil {
		return
	}
	key := p.backoffKey(rec)
	if key == "" {
		return
	}
	p.backoffMu.Lock()
	if p.probeBackoff != nil {
		delete(p.probeBackoff, key)
	}
	p.backoffMu.Unlock()
}

// isTransientMediaInfoProbeError 区分瞬时可恢复错误与确定性不可探测错误：
// - 确定性错误（0 字节文件、明确 404/不存在、不支持的容器格式等）返回 false（写 failed）；
// - 瞬时错误（HTTP 429/500/502/503/504、context deadline/canceled、网络/EOF/connection、cloud guard/冷却/限流/未登录等）返回 true（写 pending + 内存退避）。
func isTransientMediaInfoProbeError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())

	// 1. 明确确定性不可探测错误优先归类为非瞬时（永久写 failed）
	permanentMarkers := []string{
		"0 字节",
		"文件为空",
		"empty_cloud_file",
		"http 404",
		"status 404",
		"404 not found",
		"file not exist",
		"no such file",
		"不存在",
		"not found",
		"首段全为零字节",
		"非视频响应体",
		"未识别到有效的视频容器魔数头",
		"不支持的容器",
		"unsupported format",
		"invalid data found",
		"moov atom not found",
	}
	for _, m := range permanentMarkers {
		if strings.Contains(msg, m) {
			return false
		}
	}

	// 2. 标准 Go 瞬时/网络错误类型
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	// 3. HTTP 瞬时状态码（含 CDN 直链签名过期 401/403 与 408）、网络/连接异常、云盘风控/冷却/限流/未登录等特征
	transientMarkers := []string{
		"http 401", "http 403", "http 408", "http 429", "http 500", "http 502", "http 503", "http 504",
		"status 401", "status 403", "status 408", "status 429", "status 500", "status 502", "status 503", "status 504",
		"forbidden", "too many requests", "internal server error", "bad gateway", "service unavailable", "gateway timeout",
		"deadline exceeded", "context canceled", "timeout", "timed out",
		"unexpected eof", "connection reset", "connection refused", "broken pipe",
		"no such host", "network is unreachable", "tls handshake", "dial tcp", "eof",
		"cloud guard", "guard", "熔断", "冷却", "cooldown", "限流", "rate limit", "throttl", "风控",
		"未登录", "not logged in", "unauthorized", "token expired", "登录态", "cookie", "凭据", "暂不可用",
	}
	for _, m := range transientMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

func (p *MediaInfoProber) recordProbeFailure(ctx context.Context, rec *domain.StrmRecord, err error) {
	if p.Store == nil || rec == nil {
		return
	}
	mediaKey := MediaKeyForRecord(rec)
	transient := isTransientMediaInfoProbeError(err)
	status := "failed"
	if transient {
		status = "pending"
		p.recordProbeBackoff(rec)
	} else {
		p.clearProbeBackoff(rec)
	}
	normSlug := normalizeRedirectStorageSlug(rec.StorageSlug)
	if normSlug == "" {
		normSlug = "u115"
	}
	// H20-R06-09：若条目已存在 ready 且流信息完整的 MediaInfo 缓存，瞬时失败（如 502/超时/403）严禁清空已有流或降级状态。
	if transient {
		if existing, gerr := p.Store.GetStrmMediaInfo(ctx, normSlug, mediaKey); gerr == nil &&
			existing != nil && existing.ProbeStatus == "ready" && len(existing.Streams) > 0 {
			preserved := *existing
			preserved.StorageSlug = normSlug
			preserved.Streams = append([]domain.MediaStream(nil), existing.Streams...)
			preserved.LastError = err.Error()
			preserved.UpdatedAt = time.Now()
			_ = p.Store.UpsertStrmMediaInfo(ctx, &preserved)
			return
		}
	}
	_ = p.Store.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  normSlug,
		MediaKey:     mediaKey,
		MediaRelPath: rec.MediaRelPath,
		PickCode:     rec.PickCode,
		FileSize:     rec.FileSize,
		ProbedSource: "cloud_head",
		ProbeStatus:  status,
		LastError:    err.Error(),
		UpdatedAt:    time.Now(),
	})
}

func exportSidecarMediaInfoJSON(strmPath string, info *domain.StrmMediaInfo) error {
	base := strings.TrimSuffix(strmPath, filepath.Ext(strmPath))
	target := base + "-mediainfo.json"
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(target, b, 0o644)
}

func detectMediaInfoHDR(tr map[string]any) (videoRange string, dvProfile string, dvNum int) {
	hdrFmt := strings.ToLower(strField(tr, "HDR_Format") + " " + strField(tr, "HDR_Format_Commercial"))
	hdrProfile := strings.ToLower(strField(tr, "HDR_Format_Profile"))
	if strings.Contains(hdrFmt, "dolby vision") || strings.Contains(hdrProfile, "dvhe.") || strings.Contains(hdrProfile, "dvh1.") {
		if strings.Contains(hdrProfile, ".05") || strings.Contains(hdrProfile, "profile 5") {
			return "DoVi", "DVP5", 5
		}
		if strings.Contains(hdrProfile, ".07") || strings.Contains(hdrProfile, "profile 7") {
			return "DoVi", "DVP7", 7
		}
		if strings.Contains(hdrProfile, ".08") || strings.Contains(hdrProfile, "profile 8") {
			return "DoVi", "DVP8", 8
		}
		return "DoVi", "DOLBY", 8
	}
	if strings.Contains(hdrFmt, "hdr10+") || strings.Contains(hdrFmt, "smpte st 2094") {
		return "HDR10+", "", 0
	}
	if strings.Contains(hdrFmt, "smpte st 2086") || strings.Contains(hdrFmt, "hdr10") ||
		strings.Contains(strings.ToLower(strField(tr, "transfer_characteristics")), "pq") {
		return "HDR10", "", 0
	}
	if strings.Contains(strings.ToLower(strField(tr, "transfer_characteristics")), "hlg") {
		return "HLG", "", 0
	}
	return "SDR", "", 0
}

func normalizeContainer(raw, fallback string) string {
	l := strings.ToLower(raw)
	switch {
	case strings.Contains(l, "matroska") || strings.Contains(l, "mkv"):
		return "mkv"
	case strings.Contains(l, "mpeg-4") || strings.Contains(l, "mp4") || strings.Contains(l, "mov"):
		return "mp4"
	case strings.Contains(l, "mpeg-ts") || strings.Contains(l, "mpegts"):
		return "ts"
	case strings.Contains(l, "iso") || strings.Contains(l, "bdmv"):
		return "bdmv"
	case fallback != "":
		return fallback
	default:
		return "mkv"
	}
}

func normalizeCodec(raw string) string {
	l := strings.ToLower(strings.TrimSpace(raw))
	switch l {
	case "hevc", "h.265", "h265":
		return "hevc"
	case "avc", "h.264", "h264":
		return "h264"
	case "av1":
		return "av1"
	case "mlp fba", "truehd":
		return "truehd"
	case "e-ac-3", "eac3":
		return "eac3"
	case "ac-3", "ac3":
		return "ac3"
	case "ass", "ssa":
		return "ass"
	case "utf-8", "subrip", "srt":
		return "srt"
	case "pgs", "hdmv_pgs_subtitle":
		return "pgssub"
	default:
		return l
	}
}

func strField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func int64Field(m map[string]any, key string) int64 {
	s := strField(m, key)
	if s == "" {
		return 0
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f)
	}
	return 0
}

func floatField(m map[string]any, key string) float64 {
	s := strField(m, key)
	if s == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func formatProbeBytes(n int64) string {
	const unit = 1024.0
	v := float64(n)
	if v < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	for _, u := range units {
		v /= unit
		if v < unit || u == "TB" {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return fmt.Sprintf("%d B", n)
}
