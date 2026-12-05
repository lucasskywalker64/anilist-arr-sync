package config_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lucasskywalker64/anilist-arr-sync/internal/config"
)

func TestParseXML_DocumentedDefaults(t *testing.T) {
	// Minimal XML with only Port specified; all other elements should retain documented defaults
	xmlContent := []byte(`<Config>
  <Port>8080</Port>
</Config>`)

	cfg, err := config.ParseXML(xmlContent)
	if err != nil {
		t.Fatalf("unexpected error parsing partial XML: %v", err)
	}

	check := newChecker(t)

	check("Port", cfg.Port, 8080)
	check("BindAddress", cfg.BindAddress, "0.0.0.0")
	check("LogLevel", cfg.LogLevel, "Info")
	check("SyncIntervalHours", cfg.SyncIntervalHours, 4)
	check("RadarrMonitorOnAdd", cfg.RadarrMonitorOnAdd, true)
	check("ConfidenceThreshold", cfg.ConfidenceThreshold, 0.60)
	check("DeleteGraceMinutes", cfg.DeleteGraceMinutes, 60)
}

func TestParseXML_ServarrSample(t *testing.T) {
	servarrXML := []byte(`<Config>
  <BindAddress>127.0.0.1</BindAddress>
  <Port>7171</Port>
  <UrlBase>/sync</UrlBase>
  <EnableSsl>True</EnableSsl>
  <SslPort>7272</SslPort>
  <SslCertPath>/etc/ssl/cert.pem</SslCertPath>
  <SslKeyPath>/etc/ssl/key.pem</SslKeyPath>
  <AuthenticationMethod>Forms</AuthenticationMethod>
  <AuthenticationRequired>Enabled</AuthenticationRequired>
  <ApiKey>secret-api-key</ApiKey>
  <LogLevel>Debug</LogLevel>
  <ConsoleLogLevel>Warn</ConsoleLogLevel>
  <LogSizeLimit>20</LogSizeLimit>
  <LogRotate>10</LogRotate>
  <InstanceName>Custom Sync</InstanceName>
  <LaunchBrowser>False</LaunchBrowser>
  <EnableDesktopNotifications>True</EnableDesktopNotifications>
  <UpdateAutomatically>False</UpdateAutomatically>
  <UpdateMechanism>Docker</UpdateMechanism>
  <DatabasePath>/data/sync.db</DatabasePath>
  <AniListUsername>otaku42</AniListUsername>
  <AniListTvStatus>CURRENT,PLANNING</AniListTvStatus>
  <AniListMovieStatus>COMPLETED</AniListMovieStatus>
  <AniListIncludeUnreleased>True</AniListIncludeUnreleased>
  <RadarrUrl>http://localhost:7878</RadarrUrl>
  <RadarrApiKey>radarr-key</RadarrApiKey>
  <RadarrQualityProfileId>2</RadarrQualityProfileId>
  <RadarrRootFolderPath>/movies</RadarrRootFolderPath>
  <RadarrSearchOnAdd>True</RadarrSearchOnAdd>
  <SonarrUrl>http://localhost:8989</SonarrUrl>
  <SonarrApiKey>sonarr-key</SonarrApiKey>
  <SonarrQualityProfileId>3</SonarrQualityProfileId>
  <SonarrRootFolderPath>/tv</SonarrRootFolderPath>
  <SonarrSeriesType>standard</SonarrSeriesType>
  <SonarrSearchOnAdd>True</SonarrSearchOnAdd>
  <TagName>custom-tag</TagName>
  <SyncIntervalHours>6</SyncIntervalHours>
  <DateToleranceDays>7</DateToleranceDays>
  <ConfidenceThreshold>0.85</ConfidenceThreshold>
  <UnmonitorDropped>True</UnmonitorDropped>
  <UnmonitorCompleted>True</UnmonitorCompleted>
  <DeleteDropped>True</DeleteDropped>
  <DeleteCompleted>True</DeleteCompleted>
  <UnmonitorWatched>True</UnmonitorWatched>
  <DeleteWatched>True</DeleteWatched>
  <DeleteGraceMinutes>30</DeleteGraceMinutes>
  <DryRunMode>True</DryRunMode>
</Config>`)

	cfg, err := config.ParseXML(servarrXML)
	if err != nil {
		t.Fatalf("unexpected error parsing Servarr sample XML: %v", err)
	}

	check := newChecker(t)

	check("BindAddress", cfg.BindAddress, "127.0.0.1")
	check("EnableSsl", cfg.EnableSsl, true)
	check("SslCertPath", cfg.SslCertPath, "/etc/ssl/cert.pem")
	check("AniListUsername", cfg.AniListUsername, "otaku42")
	check("SonarrSeriesType", cfg.SonarrSeriesType, "standard")
	check("ConfidenceThreshold", cfg.ConfidenceThreshold, 0.85)
	check("UnmonitorDropped", cfg.UnmonitorDropped, true)
	check("UnmonitorCompleted", cfg.UnmonitorCompleted, true)
	check("DeleteDropped", cfg.DeleteDropped, true)
	check("DeleteCompleted", cfg.DeleteCompleted, true)
	check("UnmonitorWatched", cfg.UnmonitorWatched, true)
	check("DeleteWatched", cfg.DeleteWatched, true)
	check("DeleteGraceMinutes", cfg.DeleteGraceMinutes, 30)
	check("DryRunMode", cfg.DryRunMode, true)

	if err := cfg.Validate(); err != nil {
		t.Fatalf("parsed config failed validation: %v", err)
	}
}

func TestToXML_RoundTrip(t *testing.T) {
	orig := config.NewDefault()
	orig.InstanceName = "Roundtrip Test"
	orig.Port = 9999
	orig.RadarrURL = "http://radarr:7878"

	data, err := orig.ToXML()
	if err != nil {
		t.Fatalf("ToXML failed: %v", err)
	}

	xmlStr := string(data)
	if !strings.HasPrefix(xmlStr, "<Config>") {
		t.Errorf("expected XML to start with <Config>, got:\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, "<InstanceName>Roundtrip Test</InstanceName>") {
		t.Errorf("expected XML to contain InstanceName element, got:\n%s", xmlStr)
	}

	loaded, err := config.ParseXML(data)
	if err != nil {
		t.Fatalf("ParseXML of serialized XML failed: %v", err)
	}

	check := newChecker(t)

	check("InstanceName", loaded.InstanceName, orig.InstanceName)
	check("Port", loaded.Port, orig.Port)
	check("RadarrURL", loaded.RadarrURL, orig.RadarrURL)
	check("LaunchBrowser", loaded.LaunchBrowser, orig.LaunchBrowser)
}

func TestToXML_FullRoundTrip_AllFields(t *testing.T) {
	orig := &config.Config{
		BindAddress:                   "10.0.0.1",
		Port:                          8888,
		URLBase:                       "/custom-base",
		AllowedHosts:                  "example.com,localhost",
		ApplicationURL:                "https://example.com/custom-base",
		EnableSsl:                     true,
		SslPort:                       8889,
		SslCertPath:                   "/certs/cert.pem",
		SslKeyPath:                    "/certs/key.pem",
		AuthenticationMethod:          "Basic",
		AuthenticationRequired:        "Enabled",
		APIKey:                        "custom-secret-key-12345678901234",
		TrustedNetworks:               "10.0.0.0/8,172.16.0.0/12",
		UseProxy:                      true,
		ProxyType:                     "Socks5",
		ProxyHostname:                 "proxy.example.com",
		ProxyPort:                     1080,
		ProxyUsername:                 "puser",
		ProxyPassword:                 "ppass",
		ProxyIgnoredAddresses:         "192.168.1.1",
		ProxyBypassLocalAddresses:     false,
		LogLevel:                      "Debug",
		ConsoleLogLevel:               "Trace",
		LogSizeLimit:                  50,
		LogRotate:                     15,
		InstanceName:                  "Non-Default Instance",
		LaunchBrowser:                 true,
		EnableDesktopNotifications:    true,
		UpdateBranch:                  "nightly",
		UpdateAutomatically:           true,
		UpdateMechanism:               "BuiltIn",
		BackupFolder:                  "/custom/backups",
		BackupInterval:                48,
		BackupRetention:               60,
		DatabasePath:                  "/custom/data/sync.db",
		AniListUsername:               "custom_user",
		AniListTvStatus:               "CURRENT",
		AniListMovieStatus:            "PLANNING",
		AniListIncludeUnreleased:      true,
		RadarrURL:                     "http://radarr.local:7878",
		RadarrAPIKey:                  "radarr-key-999",
		RadarrQualityProfileID:        5,
		RadarrQualityProfileOverrides: config.CountryQualityProfiles{"CN": 8, "KR": 9},
		RadarrRootFolderPath:          "/media/movies",
		RadarrSearchOnAdd:             true,
		SonarrURL:                     "http://sonarr.local:8989",
		SonarrAPIKey:                  "sonarr-key-888",
		SonarrQualityProfileID:        7,
		SonarrQualityProfileOverrides: config.CountryQualityProfiles{"CN": 10, "TW": 11},
		SonarrRootFolderPath:          "/media/tv",
		SonarrSeriesType:              "standard",
		SonarrSearchOnAdd:             true,
		TagName:                       "custom-tag-name",
		SyncIntervalHours:             12,
		DateToleranceDays:             14,
		ConfidenceThreshold:           0.95,
		UnmonitorDropped:              true,
		UnmonitorCompleted:            true,
		DeleteDropped:                 true,
		DeleteCompleted:               true,
		UnmonitorWatched:              true,
		DeleteWatched:                 true,
		DeleteGraceMinutes:            45,
		DryRunMode:                    true,
	}

	data, err := orig.ToXML()
	if err != nil {
		t.Fatalf("ToXML failed: %v", err)
	}
	if !strings.Contains(string(data), "<DryRunMode>True</DryRunMode>") || strings.Contains(string(data), "FirstRunDryRun") {
		t.Fatalf("expected canonical <DryRunMode> without legacy <FirstRunDryRun>, got:\n%s", string(data))
	}

	loaded, err := config.ParseXML(data)
	if err != nil {
		t.Fatalf("ParseXML failed: %v", err)
	}

	if !reflect.DeepEqual(loaded, orig) {
		t.Errorf("parsed config does not equal original config.\nLoaded: %+v\nOriginal: %+v", loaded, orig)
	}
}

func TestParseXML_DryRunModeLegacyAlias(t *testing.T) {
	legacyOnly, err := config.ParseXML([]byte(`<Config><FirstRunDryRun>True</FirstRunDryRun></Config>`))
	if err != nil {
		t.Fatalf("ParseXML legacy alias failed: %v", err)
	}
	if !legacyOnly.DryRunMode {
		t.Fatal("expected legacy <FirstRunDryRun>True</FirstRunDryRun> to populate DryRunMode=true")
	}

	canonicalWins, err := config.ParseXML([]byte(`<Config><FirstRunDryRun>True</FirstRunDryRun><DryRunMode>False</DryRunMode></Config>`))
	if err != nil {
		t.Fatalf("ParseXML canonical precedence failed: %v", err)
	}
	if canonicalWins.DryRunMode {
		t.Fatal("expected <DryRunMode>False</DryRunMode> to take precedence over <FirstRunDryRun>True</FirstRunDryRun>")
	}
}

func TestParseXML_QualityProfileOverrides(t *testing.T) {
	xmlData := []byte(`<Config>
  <SonarrQualityProfileOverrides>
    <Override country="cn">4</Override>
    <Override country="KR">5</Override>
  </SonarrQualityProfileOverrides>
  <RadarrQualityProfileOverrides>
    <Override country="tw">6</Override>
  </RadarrQualityProfileOverrides>
</Config>`)

	cfg, err := config.ParseXML(xmlData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	if cfg.SonarrQualityProfileOverrides["CN"] != 4 || cfg.SonarrQualityProfileOverrides["KR"] != 5 {
		t.Errorf("unexpected Sonarr overrides: %+v", cfg.SonarrQualityProfileOverrides)
	}
	if cfg.RadarrQualityProfileOverrides["TW"] != 6 {
		t.Errorf("unexpected Radarr overrides: %+v", cfg.RadarrQualityProfileOverrides)
	}

	// Duplicate country code after case normalization must fail parsing.
	dupXML := []byte(`<Config>
  <SonarrQualityProfileOverrides>
    <Override country="cn">4</Override>
    <Override country="CN">5</Override>
  </SonarrQualityProfileOverrides>
</Config>`)
	if _, err := config.ParseXML(dupXML); err == nil {
		t.Fatal("expected error for duplicate country override in XML, got nil")
	}

	// Non-integer profile ID must fail parsing.
	badIntXML := []byte(`<Config>
  <RadarrQualityProfileOverrides>
    <Override country="CN">abc</Override>
  </RadarrQualityProfileOverrides>
</Config>`)
	if _, err := config.ParseXML(badIntXML); err == nil {
		t.Fatal("expected error for non-integer profile ID in XML, got nil")
	}
}

func TestParseXML_NormalizesLegacyPackageUpdateMechanism(t *testing.T) {
	xmlData := []byte(`<Config>
  <UpdateMechanism>Package</UpdateMechanism>
</Config>`)

	cfg, err := config.ParseXML(xmlData)
	if err != nil {
		t.Fatalf("unexpected error parsing legacy Package UpdateMechanism: %v", err)
	}
	if cfg.UpdateMechanism != "BuiltIn" {
		t.Fatalf("UpdateMechanism = %q, want %q", cfg.UpdateMechanism, "BuiltIn")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("normalized config failed validation: %v", err)
	}
}

func TestParseXML_InvalidXML(t *testing.T) {
	malformed := []byte(`<Config><Port>not-a-number</Port></Config>`)
	_, err := config.ParseXML(malformed)
	if err == nil {
		t.Fatal("expected error parsing malformed XML port, got nil")
	}

	invalidSyntax := []byte(`<Config><UnclosedTag></Config>`)
	_, err = config.ParseXML(invalidSyntax)
	if err == nil {
		t.Fatal("expected error parsing invalid XML syntax, got nil")
	}
}
