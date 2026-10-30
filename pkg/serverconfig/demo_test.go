package serverconfig

import (
	"strings"
	"testing"
	"time"
)

func TestDemoSectionIsTheWholePolicyOrNothing(t *testing.T) {
	zero, seven := 0, 7
	cases := []struct {
		name      string
		file      File
		wantTTL   time.Duration
		wantError string
	}{
		{name: "ordinary server", file: File{}},
		{name: "two hours", file: File{Demo: &DemoFile{RealmTTL: "120m"}, Repositories: RepositoryFile{DeletionRetentionDays: &zero}}, wantTTL: 2 * time.Hour},
		{name: "above ceiling", file: File{Demo: &DemoFile{RealmTTL: "121m"}, Repositories: RepositoryFile{DeletionRetentionDays: &zero}}, wantError: "realm_ttl"},
		{name: "below a minute", file: File{Demo: &DemoFile{RealmTTL: "30s"}, Repositories: RepositoryFile{DeletionRetentionDays: &zero}}, wantError: "realm_ttl"},
		{name: "missing ttl", file: File{Demo: &DemoFile{}, Repositories: RepositoryFile{DeletionRetentionDays: &zero}}, wantError: "realm_ttl"},
		{name: "retention implied", file: File{Demo: &DemoFile{RealmTTL: "60m"}}, wantError: "deletion_retention_days"},
		{name: "retention kept", file: File{Demo: &DemoFile{RealmTTL: "60m"}, Repositories: RepositoryFile{DeletionRetentionDays: &seven}}, wantError: "deletion_retention_days"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policy, err := resolveDemo(c.file)
			if c.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantError) {
					t.Fatalf("err=%v, want %q", err, c.wantError)
				}
				return
			}
			if err != nil || policy.Enabled != (c.file.Demo != nil) || policy.RealmTTL != c.wantTTL {
				t.Fatalf("policy=%+v err=%v", policy, err)
			}
		})
	}

	activated := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	policy := DemoPolicy{Enabled: true, RealmTTL: 2 * time.Hour}
	if policy.Expired(activated, false, activated.Add(2*time.Hour-time.Nanosecond)) || !policy.Expired(activated, false, activated.Add(2*time.Hour)) {
		t.Fatal("expiry boundary is not activation plus TTL")
	}
	if (DemoPolicy{}).Expired(activated, false, activated.Add(1000*time.Hour)) {
		t.Fatal("an ordinary server expired a realm")
	}
}

func TestDemoPhoneIsOfferedOnlyWhenConfigured(t *testing.T) {
	zero := 0
	demo := func(phone string) File {
		return File{Demo: &DemoFile{RealmTTL: "120m", PhoneRealmTTL: phone}, Repositories: RepositoryFile{DeletionRetentionDays: &zero}}
	}
	off, err := resolveDemo(demo(""))
	if err != nil || off.PhoneRealmTTL != 0 || off.PhoneRealmQuota != 0 {
		t.Fatalf("policy=%+v err=%v, want no phone demo", off, err)
	}
	on, err := resolveDemo(demo("168h"))
	if err != nil || on.PhoneRealmTTL != 7*24*time.Hour || on.PhoneRealmQuota != DemoPhoneRealmQuota || on.PhoneRealmLimit != DemoPhoneRealmLimit || on.PhoneAddressLimit != DemoPhoneAddressLimit {
		t.Fatalf("policy=%+v err=%v", on, err)
	}
	for _, invalid := range []string{"30s", "337h", "week"} {
		if _, err := resolveDemo(demo(invalid)); err == nil || !strings.Contains(err.Error(), "phone_realm_ttl") {
			t.Fatalf("%q: err=%v", invalid, err)
		}
	}
	activated := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	if on.Expired(activated, true, activated.Add(7*24*time.Hour-time.Nanosecond)) || !on.Expired(activated, true, activated.Add(7*24*time.Hour)) {
		t.Fatal("a phone realm does not live by its own TTL")
	}
	if !on.Expired(activated, false, activated.Add(2*time.Hour)) {
		t.Fatal("a desktop realm took the phone TTL")
	}
}
