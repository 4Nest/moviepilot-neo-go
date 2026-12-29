package pluginsdk

import (
	"strings"
	"testing"
)

func TestValidateCronExpr_StandardVixie(t *testing.T) {
	validCases := []string{
		"* * * * *",
		"*/5 * * * *",
		"0 */2 * * *",
		"59 23 31 12 6",
		"0 0 1 1 0",
		"0 0 1 1 7",
		"0 12 15 * 1",
		"0 12 */2 * 1",
		"10-50/10 0-23/6 1-31/15 1-12/3 0-6/2",
		"5/15 * * * *",
		"0 9 * jan *",
		"0 9 * JAN,apr,Jul,OCT *",
		"0 9 * jan-mar *",
		"0 9 * JAN-DEC/3 *",
		"0 9 * * sun",
		"0 9 * * MON,wed,FRI",
		"0 9 * * mon-fri",
		"0 9 * * MON-FRI/2",
		"0 9 * * sat-sun",
		"0 9 * * fri-sun",
		"0 9 * * mon-sun",
		"0 9 * * sun-tue",
		"0 9 * * sun-sun",
		"0 9 * * 5-7",
		"0 9 * * 0,3,6,7",
		"0 9 * * 1,fri",
		"*/59 */23 */30 */11 */6",
		"  15 3 * * mon-fri  ",
	}
	for _, expr := range validCases {
		if err := ValidateCronExpr(expr); err != nil {
			t.Errorf("ValidateCronExpr(%q) 期望合法，实际报错: %v", expr, err)
		}
	}

	invalidCases := []struct {
		name string
		expr string
	}{
		{"empty", ""},
		{"spaces_only", "   "},
		{"four_fields", "0 12 * *"},
		{"six_fields", "0 0 12 * * *"},
		{"apscheduler_last", "0 0 last * *"},
		{"quartz_question", "0 0 ? * mon"},
		{"quartz_L", "0 0 L * *"},
		{"mixed_dow_name_num", "0 9 * * mon-5"},
		{"mixed_dow_num_name", "0 9 * * 1-fri"},
		{"mixed_mon_name_num", "0 9 * jan-3 *"},
		{"mixed_mon_num_name", "0 9 * 1-mar *"},
		{"reverse_dow_names", "0 9 * * sat-mon"},
		{"reverse_dow_nums", "0 9 * * 5-1"},
		{"reverse_mon_names", "0 9 * dec-jan *"},
		{"reverse_range_min", "30-10 * * * *"},
		{"step_zero", "*/0 * * * *"},
		{"step_negative", "*/-5 * * * *"},
		{"step_plus", "*/+5 * * * *"},
		{"step_min_overflow", "*/60 * * * *"},
		{"step_hour_overflow", "0 */24 * * *"},
		{"step_dom_overflow", "0 0 */31 * *"},
		{"step_mon_overflow", "0 0 1 */12 *"},
		{"step_dow_overflow", "0 0 * * */7"},
		{"step_range_overflow", "1-3/5 * * * *"},
		{"step_name_range_overflow", "0 9 * * mon-tue/5"},
		{"step_dow_seven_start", "0 9 * * 7/2"},
		{"step_double_slash", "*/5/2 * * * *"},
		{"step_missing_val", "*/ * * * *"},
		{"step_missing_base", "/5 * * * *"},
		{"min_out_of_range", "60 * * * *"},
		{"hour_out_of_range", "0 24 * * *"},
		{"dom_zero", "0 0 0 * *"},
		{"dom_out_of_range", "0 0 32 * *"},
		{"mon_zero", "0 0 1 0 *"},
		{"mon_out_of_range", "0 0 1 13 *"},
		{"dow_out_of_range", "0 0 * * 8"},
		{"wrong_field_mon_dow_name", "0 0 1 mon *"},
		{"wrong_field_dow_mon_name", "0 0 1 * jan"},
		{"empty_list_item", "0 0 * * mon,,fri"},
		{"leading_comma", ",5 * * * *"},
		{"trailing_comma", "5, * * * *"},
		{"plus_sign_num", "+5 * * * *"},
	}
	for _, tc := range invalidCases {
		if err := ValidateCronExpr(tc.expr); err == nil {
			t.Errorf("ValidateCronExpr(%s=%q) 期望拒绝，实际返回 nil", tc.name, tc.expr)
		}
	}
}

func TestManifestValidate_CronJobs(t *testing.T) {
	baseManifest := func(cronYAML string) string {
		return "api_version: 1\nruntime: binary\nid: CronSpecDemo\nname: Cron Spec Demo\nversion: 1.0.0\nbinary: demo\n" + cronYAML
	}

	t.Run("valid_vixie_names_and_ranges", func(t *testing.T) {
		raw := baseManifest(`cron_jobs:
  - id: weekday_sync
    name: 工作日同步
    expr: "30 8 * JAN-MAR mon-fri"
  - id: weekend_clean
    name: 周末清理
    expr: "0 2 * * sat-sun"
`)
		m, err := ParseManifest([]byte(raw))
		if err != nil {
			t.Fatalf("合法静态 cron_jobs 应通过校验，实际报错: %v", err)
		}
		if len(m.CronJobs) != 2 {
			t.Fatalf("期望 2 条 cron_jobs，实际 %d", len(m.CronJobs))
		}
	})

	t.Run("rejects_invalid_expr", func(t *testing.T) {
		raw := baseManifest(`cron_jobs:
  - id: bad_last
    name: 非法 last
    expr: "0 0 last * *"
`)
		_, err := ParseManifest([]byte(raw))
		if err == nil {
			t.Fatal("包含 APScheduler last 的静态 manifest.cron_jobs 应校验失败")
		}
		if !strings.Contains(err.Error(), "bad_last") {
			t.Fatalf("错误信息应包含 job ID，实际: %v", err)
		}
	})

	t.Run("rejects_empty_expr", func(t *testing.T) {
		raw := baseManifest(`cron_jobs:
  - id: empty_expr_job
    name: 空表达式
    expr: ""
`)
		_, err := ParseManifest([]byte(raw))
		if err == nil || !strings.Contains(err.Error(), "empty_expr_job") {
			t.Fatalf("空表达式静态 cron_jobs 应报错并含 job ID，实际: %v", err)
		}
	})

	t.Run("rejects_duplicate_and_empty_id", func(t *testing.T) {
		dupRaw := baseManifest(`cron_jobs:
  - id: same_job
    expr: "0 * * * *"
  - id: same_job
    expr: "30 * * * *"
`)
		if _, err := ParseManifest([]byte(dupRaw)); err == nil || !strings.Contains(err.Error(), "same_job") {
			t.Fatalf("重复 cron_jobs.id 应报错，实际: %v", err)
		}

		emptyIDRaw := baseManifest(`cron_jobs:
  - id: ""
    expr: "0 * * * *"
`)
		if _, err := ParseManifest([]byte(emptyIDRaw)); err == nil {
			t.Fatal("空 cron_jobs.id 应报错")
		}
	})
}
