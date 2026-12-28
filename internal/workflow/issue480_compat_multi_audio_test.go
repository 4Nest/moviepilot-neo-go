package workflow

import (
	"encoding/json"
	"testing"
)

func TestDecodeCompatParsedMediaMultiAudio(t *testing.T) {
	t.Run("标准 JSON 快速路径保留 multi_audio", func(t *testing.T) {
		raw := json.RawMessage(`{
			"isfile": true,
			"title": "Sample Movie",
			"audio_encode": "DTS 5.1",
			"audio_channels": "5.1",
			"multi_audio": "4Audio"
		}`)
		pm, err := decodeCompatParsedMedia(raw)
		if err != nil {
			t.Fatalf("decodeCompatParsedMedia 失败: %v", err)
		}
		if pm == nil {
			t.Fatal("decodeCompatParsedMedia 返回 nil")
		}
		if pm.AudioEncode != "DTS 5.1" || pm.AudioChannels != "5.1" || pm.MultiAudio != "4Audio" {
			t.Fatalf("字段解码不符: audio=%q channels=%q multi=%q", pm.AudioEncode, pm.AudioChannels, pm.MultiAudio)
		}
	})

	t.Run("异形字段触发兼容逐字段解码保留 multi_audio", func(t *testing.T) {
		// isfile="true" 与 begin_season="1" 为字符串，强制触发标准 json.Unmarshal 失败并走兼容逐字段回退路径
		raw := json.RawMessage(`{
			"isfile": "true",
			"name": "Sample Show",
			"begin_season": "1",
			"audio_encode": "DTS-HD MA 5.1",
			"audio_channels": "5.1",
			"multi_audio": "4Audio",
			"audio_tags": "国语"
		}`)
		pm, err := decodeCompatParsedMedia(raw)
		if err != nil {
			t.Fatalf("decodeCompatParsedMedia 兼容回退失败: %v", err)
		}
		if pm == nil {
			t.Fatal("decodeCompatParsedMedia 返回 nil")
		}
		if !pm.IsFile || pm.Title != "Sample Show" {
			t.Fatalf("基础字段解码不符: isfile=%v title=%q", pm.IsFile, pm.Title)
		}
		if pm.AudioEncode != "DTS-HD MA 5.1" || pm.AudioChannels != "5.1" || pm.MultiAudio != "4Audio" {
			t.Fatalf("音频字段解码不符: audio=%q channels=%q multi=%q", pm.AudioEncode, pm.AudioChannels, pm.MultiAudio)
		}
	})
}
