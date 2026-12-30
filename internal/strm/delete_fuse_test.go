package strm

import "testing"

func TestStrmDeleteFuseShouldTrip(t *testing.T) {
	c := DefaultStrmDeleteFuseConfig()
	if c.ShouldTrip(50, 1000) {
		t.Fatal("50/1000 未超过 50 且未超 5%，不应熔断")
	}
	if !c.ShouldTrip(51, 1000) {
		t.Fatal("51 且 5.1% 应触发 both 熔断")
	}
	if c.ShouldTrip(51, 2000) {
		t.Fatal("51 但 2.55% 不应触发 both 熔断")
	}
	c.Mode = "count"
	if !c.ShouldTrip(51, 2000) {
		t.Fatal("count 模式 51 应熔断")
	}
	c.Mode = "percent"
	if c.ShouldTrip(5, 100) || !c.ShouldTrip(6, 100) {
		t.Fatal("percent 模式阈值应为 5%")
	}
	c.Mode = "off"
	c.Enabled = false
	if c.ShouldTrip(100, 100) {
		t.Fatal("关闭后不应熔断")
	}
}

func TestNormalizeStrmDeleteFuseConfig(t *testing.T) {
	got, err := NormalizeStrmDeleteFuseConfig(StrmDeleteFuseConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxCount != 50 || got.MaxPercent != 5.0 || got.Mode != "both" {
		t.Fatalf("默认阈值错误: %+v", got)
	}
	if _, err := NormalizeStrmDeleteFuseConfig(StrmDeleteFuseConfig{Mode: "bogus"}); err == nil {
		t.Fatal("未知 mode 应报错")
	}
}

func TestStrmDeleteFuseOffModeAndPercentValidation(t *testing.T) {
	c := DefaultStrmDeleteFuseConfig()
	c.Mode = "off"
	c.Enabled = true
	if c.ShouldTrip(100, 100) {
		t.Fatal(`mode=off 时即使 Enabled=true 也不应熔断`)
	}
	if _, err := NormalizeStrmDeleteFuseConfig(StrmDeleteFuseConfig{Enabled: true, MaxPercent: 101}); err == nil {
		t.Fatal("MaxPercent > 100 应校验报错")
	}
}

func TestStrmDeleteFuseZeroTotalCountsAsFullPercent(t *testing.T) {
	c := DefaultStrmDeleteFuseConfig()
	c.Mode = "percent"
	if !c.ShouldTrip(1, 0) {
		t.Fatal("total==0 且 deleting>0 应视作 100% 命中")
	}
	if c.ShouldTrip(0, 0) {
		t.Fatal("deleting==0 不应熔断")
	}
}
