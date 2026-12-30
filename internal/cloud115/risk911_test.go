package cloud115

import (
	"context"
	"testing"
	"time"
)

func TestIs115Risk911Code(t *testing.T) {
	cases := []struct {
		code, msg string
		want      bool
	}{
		{"911", "", true},
		{"", "captcha_911", true},
		{"", "验证账号弹窗被拦截", true},
		{"911", "风控验证", true},
		{"429", "HTTP 429 限流", false},
		{"990001", "登录超时，请重新登录", false},
		{"", "普通文件 911 号", false},
	}
	for _, tc := range cases {
		if got := is115Risk911Code(tc.code, tc.msg); got != tc.want {
			t.Errorf("is115Risk911Code(%q,%q)=%v want=%v", tc.code, tc.msg, got, tc.want)
		}
	}
}

func TestTripGuard911State(t *testing.T) {
	q := NewQoSScheduler("u115", 2.5, 1, time.Minute, nil, nil)
	q.TripGuard911(context.Background(), "code=911")
	st := q.GuardState()
	if !st.Risk911 || !st.Tripped || st.Risk911Hint == "" {
		t.Fatalf("TripGuard911 后 GuardState 应带 risk_911: %+v", st)
	}
	if !q.IsGlobalGuardActive() {
		t.Fatal("TripGuard911 后 IsGlobalGuardActive 应为 true")
	}
	q.ResetGuard()
	if q.GuardState().Risk911 {
		t.Fatal("ResetGuard 后 risk_911 应清除")
	}
}

func TestGuardRisk911SnapshotRoundTrip(t *testing.T) {
	q := NewQoSScheduler("u115", 2.5, 1, time.Minute, nil, nil)
	q.TripGuard911(context.Background(), "code=911")
	snap := q.ExportGuardSnapshot()
	if !snap.GuardRisk911 {
		t.Fatal("ExportGuardSnapshot 应包含 guardRisk911 持久化字段")
	}
	q2 := NewQoSScheduler("u115", 2.5, 1, time.Minute, nil, nil)
	q2.RestoreGuardSnapshot(snap)
	st := q2.GuardState()
	if !st.Risk911 || st.Risk911Hint == "" {
		t.Fatalf("RestoreGuardSnapshot 后应恢复 911 状态与提示: %+v", st)
	}
}
