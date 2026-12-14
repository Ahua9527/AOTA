package s3

import "testing"

func TestTargetFollowsSDKRouting(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://s3.example.com", "HTTPS://S3.Example.COM:443/", true},
		{"http://s3.example.com:80", "http://s3.example.com", true},
		{"https://s3.example.com/gateway", "https://s3.example.com/gateway/", true},
		{"https://s3.example.com/gateway//", "https://s3.example.com/gateway/", false},
		{"https://s3.example.com/Gateway", "https://s3.example.com/gateway", false},
		{"http://s3.example.com", "https://s3.example.com", false},
		{"https://s3.example.com:80", "https://s3.example.com", false},
		{"https://s3.example.com:9000", "https://s3.example.com", false},
		{"http://[FE80::1%25LinkA]:9000", "http://[fe80::1%25LinkA]:9000", true},
		{"http://[fe80::1%25LinkA]:9000", "http://[fe80::1%25linka]:9000", false},
	} {
		a, errA := Target(tc.a, "bucket")
		b, errB := Target(tc.b, "bucket")
		if errA != nil || errB != nil || (a == b) != tc.same {
			t.Errorf("%s vs %s: %q %q (%v, %v), want same=%v", tc.a, tc.b, a, b, errA, errB, tc.same)
		}
	}
	a, _ := Target("https://s3.example.com", "bucket")
	if b, _ := Target("https://s3.example.com", "Bucket"); a == b {
		t.Error("buckets differing in case must not match")
	}
}
