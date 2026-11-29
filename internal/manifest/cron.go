package manifest

import (
	"fmt"
	"strconv"
	"strings"
)

var cronWeekdays = [8]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// CronToOnCalendar converts a standard 5-field cron expression (or @hourly/@daily/@weekly/@monthly/@yearly)
// into a valid systemd OnCalendar= specification.
func CronToOnCalendar(expr string) (string, error) {
	s := strings.TrimSpace(expr)
	switch s {
	case "@hourly":
		return "hourly", nil
	case "@daily", "@midnight":
		return "daily", nil
	case "@weekly":
		return "weekly", nil
	case "@monthly":
		return "monthly", nil
	case "@yearly", "@annually":
		return "yearly", nil
	}

	fields := strings.Fields(s)
	if len(fields) != 5 {
		return "", fmt.Errorf("cron schedule %q: expected 5 fields (min hour dom mon dow) or @shorthand", expr)
	}

	if fields[2] != "*" && fields[4] != "*" {
		return "", fmt.Errorf("cron schedule %q sets both day-of-month and day-of-week (ambiguous OR vs AND semantics); use native on_calendar instead", expr)
	}

	minPart, err := convertCronField(fields[0], 0, 59, true)
	if err != nil {
		return "", fmt.Errorf("cron minute %q: %w", fields[0], err)
	}
	hourPart, err := convertCronField(fields[1], 0, 23, true)
	if err != nil {
		return "", fmt.Errorf("cron hour %q: %w", fields[1], err)
	}
	domPart, err := convertCronField(fields[2], 1, 31, false)
	if err != nil {
		return "", fmt.Errorf("cron day-of-month %q: %w", fields[2], err)
	}
	monPart, err := convertCronField(fields[3], 1, 12, false)
	if err != nil {
		return "", fmt.Errorf("cron month %q: %w", fields[3], err)
	}
	dowPart, err := convertCronDOW(fields[4])
	if err != nil {
		return "", fmt.Errorf("cron day-of-week %q: %w", fields[4], err)
	}

	dateTime := fmt.Sprintf("*-%s-%s %s:%s:00", monPart, domPart, hourPart, minPart)
	if dowPart != "" {
		return dowPart + " " + dateTime, nil
	}
	return dateTime, nil
}

func convertCronField(field string, minVal, maxVal int, padTwo bool) (string, error) {
	if field == "*" {
		return "*", nil
	}
	items := strings.Split(field, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		base, stepStr, hasStep := strings.Cut(item, "/")
		var step int
		if hasStep {
			var err error
			step, err = strconv.Atoi(stepStr)
			if err != nil || step <= 0 || step > maxVal {
				return "", fmt.Errorf("invalid step %q", stepStr)
			}
		}

		fmtNum := func(n int) string {
			if padTwo {
				return fmt.Sprintf("%02d", n)
			}
			return strconv.Itoa(n)
		}

		var converted string
		switch {
		case base == "*":
			if hasStep {
				converted = fmt.Sprintf("%s/%d", fmtNum(minVal), step)
			} else {
				converted = "*"
			}
		case strings.Contains(base, "-"):
			loStr, hiStr, _ := strings.Cut(base, "-")
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 != nil || err2 != nil || lo < minVal || hi > maxVal || lo > hi {
				return "", fmt.Errorf("invalid range %q (bounds %d..%d)", base, minVal, maxVal)
			}
			converted = fmt.Sprintf("%s..%s", fmtNum(lo), fmtNum(hi))
			if hasStep {
				converted += fmt.Sprintf("/%d", step)
			}
		default:
			n, err := strconv.Atoi(base)
			if err != nil || n < minVal || n > maxVal {
				return "", fmt.Errorf("invalid value %q (bounds %d..%d)", base, minVal, maxVal)
			}
			converted = fmtNum(n)
			if hasStep {
				converted += fmt.Sprintf("/%d", step)
			}
		}
		out = append(out, converted)
	}
	return strings.Join(out, ","), nil
}

func convertCronDOW(field string) (string, error) {
	if field == "*" {
		return "", nil
	}
	items := strings.Split(field, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		if strings.Contains(item, "/") {
			return "", fmt.Errorf("step syntax %q not supported for day-of-week", item)
		}
		if strings.Contains(item, "-") {
			loStr, hiStr, _ := strings.Cut(item, "-")
			lo, err1 := strconv.Atoi(loStr)
			hi, err2 := strconv.Atoi(hiStr)
			if err1 != nil || err2 != nil || lo < 0 || hi > 7 || lo > hi {
				return "", fmt.Errorf("invalid weekday range %q", item)
			}
			if lo == 0 && hi == 7 {
				out = append(out, "Sun..Sat")
			} else {
				out = append(out, cronWeekdays[lo]+".."+cronWeekdays[hi])
			}
			continue
		}
		n, err := strconv.Atoi(item)
		if err != nil || n < 0 || n > 7 {
			return "", fmt.Errorf("invalid weekday %q (bounds 0..7)", item)
		}
		out = append(out, cronWeekdays[n])
	}
	return strings.Join(out, ","), nil
}
