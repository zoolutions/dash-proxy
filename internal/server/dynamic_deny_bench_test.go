package server

import (
	"net/http/httptest"
	"testing"
)

// BenchmarkRejectDenied_FileRules is what every request to a service with a
// deny rules file pays in rejectDenied, the polled rules' empty slot
// included. The client is on no rule, so every check runs to the end.
func BenchmarkRejectDenied_FileRules(b *testing.B) {
	service := &Service{name: "service1", denyRules: benchmarkDenyRulesList(b, 20_000)}
	benchmarkRejectDenied(b, service)
}

// BenchmarkRejectDenied_PolledRules is the same list arriving from a deny
// source instead: one atomic load and the same lookup.
func BenchmarkRejectDenied_PolledRules(b *testing.B) {
	list, err := newDenyList(nil, nil, nil, nil, "")
	if err != nil {
		b.Fatal(err)
	}

	service := &Service{name: "service1", denyRules: list}
	service.SetDynamicDenyRules(benchmarkDenyRulesList(b, 20_000).networks)
	benchmarkRejectDenied(b, service)
}

func benchmarkRejectDenied(b *testing.B, service *Service) {
	b.Helper()

	req := testRequestFrom("198.18.0.1:44321")
	req.Host = "shop.example"
	w := httptest.NewRecorder()

	b.ReportAllocs()
	for b.Loop() {
		if service.rejectDenied(w, req) {
			b.Fatal("the benchmark client must not be denied")
		}
	}
}
