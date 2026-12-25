package shortref

import (
	"reflect"
	"strings"
	"testing"
)

// People and agents keep links, so the link of a record must never change.
func TestALinkGivenOutBeforeStillNamesItsRecord(t *testing.T) {
	if got, want := Alias("telegram:msg/1234567890123456789", 10), "bduh9xeghc"; got != want {
		t.Fatalf("link = %q, want %q", got, want)
	}
}

func TestBuildExtendsCollisions(t *testing.T) {
	entries, err := buildWithAliasAvoidingAliases([]string{"source:b", "source:c", "source:a"}, MinLength, craftedAlias, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []ShortReferenceEntry{
		{FullRef: "source:a", Alias: "22222a"},
		{FullRef: "source:b", Alias: "22222b"},
		{FullRef: "source:c", Alias: "33333"},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("entries = %#v, want %#v", entries, want)
	}

	lookupEntries := LookupEntries(entries)
	for _, wantEntry := range []ShortReferenceEntry{
		{FullRef: "source:a", Alias: "22222"},
		{FullRef: "source:b", Alias: "22222"},
		{FullRef: "source:a", Alias: "22222a"},
		{FullRef: "source:b", Alias: "22222b"},
		{FullRef: "source:c", Alias: "33333"},
	} {
		if !containsEntry(lookupEntries, wantEntry) {
			t.Fatalf("lookup entries missing %#v in %#v", wantEntry, lookupEntries)
		}
	}
}

func craftedAlias(fullRef string, length int) string {
	aliases := map[string]string{
		"source:a": "22222a",
		"source:b": "22222b",
		"source:c": "33333c",
	}
	alias := aliases[fullRef]
	if length <= len(alias) {
		return alias[:length]
	}
	return alias + strings.Repeat("z", length-len(alias))
}

func containsEntry(entries []ShortReferenceEntry, want ShortReferenceEntry) bool {
	for _, entry := range entries {
		if entry == want {
			return true
		}
	}
	return false
}
