package job

import (
	"strings"
	"testing"
	"time"

	"github.com/stuparm/vidan/internal/source"
)

// TestKebab: the vectors come from the reference implementation, run on
// made-up names (quirks included: IPv6 → i-pv6).
func TestKebab(t *testing.T) {
	for in, want := range map[string]string{
		"ACMEWidgetCacheHitRatioLow":  "acme-widget-cache-hit-ratio-low",
		"KubernetesPodOOMKilled":      "kubernetes-pod-oom-killed",
		"ThumbnailWorkerCPUUsageHigh": "thumbnail-worker-cpu-usage-high",
		"ApiServerPanic":              "api-server-panic",
		"Api5xx_Errors.High":          "api5xx-errors-high",
		"__Odd  Name__":               "odd-name",
		"HTTPSProxyDown":              "https-proxy-down",
		"IPv6RouteFlap":               "i-pv6-route-flap",
		"DBQueryP99High":              "db-query-p99-high",
		"X":                           "x",
	} {
		if got := Kebab(in); got != want {
			t.Errorf("Kebab(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBranchName(t *testing.T) {
	const tmpl = "{labels.alertname|kebab}-{occurred|01-02-15h-04m}"
	cet := time.FixedZone("CET", 3600)
	j := Job{Group: "ApiServerPanic{deployment=x}", Items: []source.Item{
		{Labels: map[string]string{"alertname": "ApiServerPanic"}, OccurredAt: time.Date(2026, 3, 4, 10, 2, 0, 0, cet)},
		{Labels: map[string]string{"alertname": "ApiServerPanic"}, OccurredAt: time.Date(2026, 3, 4, 9, 59, 41, 0, cet)}, // the earliest, in UTC 08:59
	}}
	name, err := BranchName(tmpl, j)
	if err != nil || name != "api-server-panic-03-04-08h-59m" {
		t.Fatalf("BranchName = %q, %v", name, err)
	}
	re, err := BranchPattern(tmpl, j)
	if err != nil {
		t.Fatal(err)
	}
	for b, want := range map[string]bool{
		name:                                 true,
		"api-server-panic-12-24-23h-05m":     true, // another firing
		"api-server-panic-03-04-08h-59m-fix": false,
		"x-api-server-panic-03-04-08h-59m":   false,
		"api-server-panic-1-07-08h-59m":      false,
		"api-server-panics-03-04-08h-59m":    false,
	} {
		if re.MatchString(b) != want {
			t.Errorf("pattern %s on %q: %v", re, b, !want)
		}
	}
	// Literal text is literal in the pattern; {group} and a plain label work too.
	if n, err := BranchName("fix/{group|kebab}.{labels.alertname}", j); err != nil || n != "fix/api-server-panic-deployment-x.ApiServerPanic" {
		t.Errorf("group: %q, %v", n, err)
	}
	if re, _ := BranchPattern("fix.{labels.alertname|kebab}", j); re.MatchString("fixXapi-server-panic") {
		t.Error("a literal dot matched any character")
	}
	if _, err := BranchName("{labels.service|kebab}-x", j); err == nil || !strings.Contains(err.Error(), "no label service") {
		t.Errorf("missing label: %v", err)
	}
}
