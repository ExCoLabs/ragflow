package config

import (
	"testing"

	"github.com/spf13/viper"
)

func TestParseSyncerConfigDefaultsWithoutSection(t *testing.T) {
	var c Config
	if err := c.ParseSyncerConfig(viper.New()); err != nil {
		t.Fatal(err)
	}
	host, port, err := c.GetIngestorHost()
	if err != nil {
		t.Fatalf("syncer endpoint must resolve without a file_syncer section: %v", err)
	}
	if host != "0.0.0.0" || port != 9384 {
		t.Fatalf("got %s:%d, want 0.0.0.0:9384", host, port)
	}
}
