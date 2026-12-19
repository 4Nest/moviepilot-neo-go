package domain

import "testing"

func TestMediaStreamDisplayAndShellDetection(t *testing.T) {
	// 1. 视频：4K HEVC HDR10
	v := MediaStream{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160, VideoRange: "HDR10"}
	EnrichMediaStreamDisplay(&v)
	if v.VideoRange != "HDR" || v.VideoRangeType != "HDR10" || v.DisplayTitle != "4K HEVC HDR10" {
		t.Fatalf("视频 HDR10 规范化异常: %+v", v)
	}

	// 2. 视频：1080p H264 SDR
	v2 := MediaStream{Index: 0, Type: "Video", Codec: "h264", Width: 1920, Height: 1080}
	EnrichMediaStreamDisplay(&v2)
	if v2.VideoRange != "SDR" || v2.VideoRangeType != "SDR" || v2.DisplayTitle != "1080p H264 SDR" {
		t.Fatalf("视频 SDR 规范化异常: %+v", v2)
	}

	// 3. 音频：English EAC3 5.1 (默认)
	a := MediaStream{Index: 1, Type: "Audio", Codec: "eac3", Language: "eng", Channels: 6, IsDefault: true, Title: "Original"}
	EnrichMediaStreamDisplay(&a)
	if a.DisplayLanguage != "English" || a.ChannelLayout != "5.1" || a.DisplayTitle != "English EAC3 5.1 (默认)" || a.Title != "Original" {
		t.Fatalf("音频规范化异常: %+v", a)
	}

	// 4. 字幕：Chinese Simplified (SRT)
	sub := MediaStream{Index: 2, Type: "Subtitle", Codec: "subrip", Language: "zh-cn", Title: "简体中文"}
	EnrichMediaStreamDisplay(&sub)
	if sub.DisplayLanguage != "Chinese Simplified" || !sub.IsTextSubtitleStream || sub.DisplayTitle != "Chinese Simplified (SRT)" || sub.Title != "简体中文" {
		t.Fatalf("字幕规范化异常: %+v", sub)
	}

	// 5. 空壳判定
	shell := &StrmMediaInfo{
		Container: "mkv",
		Streams:   []MediaStream{{Index: 0, Type: "Video", Codec: "hevc", IsDefault: true}},
	}
	if !IsShellMediaInfo(shell) {
		t.Fatalf("无宽高且无音字幕的探测结果应判定为空壳")
	}
	realMI := &StrmMediaInfo{
		Container: "mkv",
		Streams:   []MediaStream{{Index: 0, Type: "Video", Codec: "hevc", Width: 1920, Height: 1080}},
	}
	if IsShellMediaInfo(realMI) {
		t.Fatalf("具备有效宽高的视频流不应判定为空壳")
	}
	audioOnly := &StrmMediaInfo{
		Container: "mkv",
		Streams:   []MediaStream{{Index: 0, Type: "Audio", Codec: "aac"}},
	}
	if IsShellMediaInfo(audioOnly) {
		t.Fatalf("具备有效音频流不应判定为空壳")
	}
}
