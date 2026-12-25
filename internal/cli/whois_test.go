package cli

import (
	"reflect"
	"strings"
	"testing"

	"github.com/illiakochedykov/sff/pkg/auth"
)

func TestParseWhois(t *testing.T) {
	const (
		u1 = "005000000000AAA"
		u2 = "005000000000BBB"
		o1 = "00D000000000AAA"
		o2 = "00D000000000BBB"
	)
	tests := []struct {
		name, text string
		orgs       []string
		users      []whoisUser
	}{
		{"email", "exception by user/organization: " + u1 + "/" + o1 +
			"\nSource organization: " + o2 + " (null)\njob id '707000000000AAA'",
			[]string{o1, o2}, []whoisUser{{ID: u1, OrgID: o1}}},
		{"org only", o1, []string{o1}, []whoisUser{}},
		{"user only", u1, nil, []whoisUser{{ID: u1}}},
		{"separate args", o1 + " " + u1, []string{o1}, []whoisUser{{ID: u1, OrgID: o1}}},
		{"two pairs", u1 + "/" + o1 + "\n" + u2 + "/" + o2,
			[]string{o1, o2}, []whoisUser{{ID: u1, OrgID: o1}, {ID: u2, OrgID: o2}}},
		{"15 and 18 are one org", o1 + " " + o1 + "XYZ", []string{o1}, []whoisUser{}},
		{"wrong length", o1 + "X", nil, []whoisUser{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orgs, users := parseWhois(tt.text)
			if !reflect.DeepEqual(orgs, tt.orgs) || !reflect.DeepEqual(users, tt.users) {
				t.Errorf("got %v %+v, want %v %+v", orgs, users, tt.orgs, tt.users)
			}
		})
	}
}

func TestConnectionsFor(t *testing.T) {
	stored := []*auth.OrgSummary{
		{Username: "a", OrgID: "00D000000000AAAXYZ"},
		{Username: "b", OrgID: "00D000000000aaaXYZ"}, // IDs are case-sensitive
		{Username: "c", OrgID: "00D000000000AAAXYZ"},
	}
	for _, id := range []string{"00D000000000AAA", "00D000000000AAAXYZ"} {
		got := connectionsFor(stored, id)
		if len(got) != 2 || got[0].Username != "a" || got[1].Username != "c" {
			t.Errorf("connectionsFor(%s) = %v", id, got)
		}
	}
}

func TestPrintWhois(t *testing.T) {
	active := false
	var b strings.Builder
	err := printWhois(&b, []whoisOrg{
		{ID: "00D1", Connections: []*auth.OrgSummary{{Aliases: []string{"uat"}, Username: "me", IsSandbox: true, InstanceURL: "https://x"}}},
		{ID: "00D2"},
	}, []whoisUser{
		{ID: "0051", OrgID: "00D1", Org: "uat", Name: "Ann", Username: "ann@x", IsActive: &active},
		{ID: "0052", Error: "user not found in uat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `Org ID       00D1
Alias        uat
Type         sandbox
Instance URL https://x

Org ID       00D2
Error        no stored connection

User ID      0051
Name         Ann
Username     ann@x
Active       false

User ID      0052
Error        user not found in uat
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
