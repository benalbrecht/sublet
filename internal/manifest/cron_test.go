package manifest

import "testing"

func TestCronToOnCalendar(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"@hourly", "hourly"},
		{"@daily", "daily"},
		{"@weekly", "weekly"},
		{"*/5 * * * *", "*-*-* *:00/5:00"},
		{"0 3 * * *", "*-*-* 03:00:00"},
		{"30 9 * * 1-5", "Mon..Fri *-*-* 09:30:00"},
		{"0 0 1,15 * *", "*-*-1,15 00:00:00"},
		{"15 2 * * 0,6", "Sun,Sat *-*-* 02:15:00"},
	}
	for _, tc := range cases {
		got, err := CronToOnCalendar(tc.in)
		if err != nil {
			t.Errorf("CronToOnCalendar(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("CronToOnCalendar(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"", "* * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "0 3 15 * 1"} {
		if _, err := CronToOnCalendar(bad); err == nil {
			t.Errorf("expected error for invalid cron %q", bad)
		}
	}
}

func TestManifestCronScheduleParsing(t *testing.T) {
	m, err := Parse([]byte(`
app = "cronapp"
[[routes]]
port = 3000
domains = ["cronapp.example.com"]
[cron.sync]
schedule = "*/15 * * * 1-5"
command = "npm run sync"
`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got := m.Cron["sync"].OnCalendar; got != "Mon..Fri *-*-* *:00/15:00" {
		t.Fatalf("OnCalendar = %q, want %q", got, "Mon..Fri *-*-* *:00/15:00")
	}

	// Reject specifying both on_calendar and schedule.
	if _, err := Parse([]byte(`
app = "cronapp"
[[routes]]
port = 3000
domains = ["cronapp.example.com"]
[cron.sync]
on_calendar = "daily"
schedule = "0 3 * * *"
command = "npm run sync"
`)); err == nil {
		t.Fatal("expected error when both on_calendar and schedule are specified")
	}
}
