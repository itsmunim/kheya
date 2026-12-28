package config

import (
	"fmt"
	"testing"
)

func BenchmarkLookup100k(b *testing.B) {
	const n = 100000
	sites := make([]Site, n)
	hosts := make([]string, n)
	for i := range sites {
		hosts[i] = fmt.Sprintf("site-%d.example.com", i)
		sites[i] = Site{ID: fmt.Sprintf("site-%d", i), Hosts: []string{hosts[i]}, Bucket: "shared", Prefix: fmt.Sprintf("sites/%d", i)}
	}
	snap, err := Compile(&Config{Storage: StorageConfig{Endpoint: "https://example.invalid"}, Sites: sites})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if snap.Lookup(hosts[i%n]) == nil {
			b.Fatal("lookup miss")
		}
	}
}
