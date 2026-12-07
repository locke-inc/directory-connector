package sync

import (
	"github.com/locke-inc/directory-connector/internal/config"
	"github.com/locke-inc/directory-connector/internal/ldap"
	"testing"
)

func TestGroupIncludedBareCNAndDNPatterns(t *testing.T) {
	target := &ldap.ADGroup{CN: "LockeUsers", DistinguishedName: "CN=LockeUsers,OU=LockeID,OU=VP-Users,DC=corp,DC=example,DC=com"}
	other := &ldap.ADGroup{CN: "Accounting", DistinguishedName: "CN=Accounting,OU=VP-Users,DC=corp,DC=example,DC=com"}
	cases := []struct {
		name             string
		include, exclude []string
		group            *ldap.ADGroup
		want             bool
	}{
		{name: "VP style bare CN includes target", include: []string{"LockeUsers"}, group: target, want: true},
		{name: "VP style bare CN excludes other groups", include: []string{"LockeUsers"}, group: other, want: false},
		{name: "bare CN is case insensitive", include: []string{"lockeusers"}, group: target, want: true},
		{name: "bare CN does not match prefix", include: []string{"Locke"}, group: target, want: false},
		{name: "full DN remains supported", include: []string{target.DistinguishedName}, group: target, want: true},
		{name: "DN glob remains supported", include: []string{"CN=Locke*,OU=LockeID,*"}, group: target, want: true},
		{name: "bare CN exclusion takes precedence", include: []string{target.DistinguishedName}, exclude: []string{"LockeUsers"}, group: target, want: false},
		{name: "DN exclusion takes precedence over bare inclusion", include: []string{"LockeUsers"}, exclude: []string{target.DistinguishedName}, group: target, want: false},
		{name: "glob exclusion takes precedence", include: []string{"LockeUsers"}, exclude: []string{"CN=Locke*,OU=LockeID,*"}, group: target, want: false},
		{name: "no filter includes all", group: other, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{syncCfg: config.SyncConfig{GroupInclude: tc.include, GroupExclude: tc.exclude}}
			if got := e.groupIncluded(tc.group); got != tc.want {
				t.Fatalf("groupIncluded=%v, want %v", got, tc.want)
			}
		})
	}
}
