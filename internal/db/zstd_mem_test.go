package db

import (
	"encoding/json"
	"runtime"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMediaStreamsZstdLowMemAndLegacyCompat(t *testing.T) {
	streams := []domain.MediaStream{
		{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160, BitRate: 18500000},
		{Index: 1, Type: "Audio", Codec: "eac3", Language: "chi", Channels: 6, BitRate: 640000},
		{Index: 2, Type: "Subtitle", Codec: "subrip", Language: "chi", Title: "简中"},
	}

	// 1. 兼容校验：旧版 SpeedBetterCompression 大窗口压缩的数据可被低内存解码器无损解压。
	legacyEnc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatalf("创建 legacy zstd 编码器失败: %v", err)
	}
	rawJSON, err := json.Marshal(streams)
	if err != nil {
		t.Fatalf("序列化 streams 失败: %v", err)
	}
	legacyBlob := legacyEnc.EncodeAll(rawJSON, nil)
	legacyEnc.Close()

	decodedLegacy, err := DecompressMediaStreams(legacyBlob)
	if err != nil {
		t.Fatalf("解压旧格式 zstd 帧失败: %v", err)
	}
	if len(decodedLegacy) != len(streams) || decodedLegacy[0].Codec != "hevc" {
		t.Fatalf("解压旧格式数据不匹配: got=%+v", decodedLegacy)
	}

	// 2. 并发压测 + 内存驻留校验：多核并发压缩后编码器常驻内存不得膨胀。
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				blob, cerr := CompressMediaStreams(streams)
				if cerr != nil {
					t.Errorf("CompressMediaStreams 失败: %v", cerr)
					return
				}
				got, derr := DecompressMediaStreams(blob)
				if derr != nil || len(got) != len(streams) {
					t.Errorf("DecompressMediaStreams 失败: err=%v len=%d", derr, len(got))
					return
				}
			}
		}()
	}
	wg.Wait()

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc && (after.HeapAlloc-before.HeapAlloc) > 4*1024*1024 {
		t.Fatalf("并发 zstd 编解码后常驻堆增量过大: delta=%.2f MiB (期望 <4 MiB)",
			float64(after.HeapAlloc-before.HeapAlloc)/(1024*1024))
	}
}
