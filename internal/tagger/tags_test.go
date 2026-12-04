package tagger

import (
	"reflect"
	"testing"
)

func TestNumberPairsFollowTheFormat(t *testing.T) {
	current := map[string][]string{"TRACKNUMBER": {"3/12"}}
	values := map[string][]string{"trackNumber": {"4"}}

	mp3 := changesFor("mpeg", current, []string{"trackNumber"}, values)
	if got := mp3["TRACKNUMBER"]; !reflect.DeepEqual(got, []string{"4/12"}) {
		t.Errorf("mpeg: %v", got)
	}
	flac := changesFor("flac", current, []string{"trackNumber"}, values)
	if got := flac["TRACKNUMBER"]; !reflect.DeepEqual(got, []string{"4"}) {
		t.Errorf("flac number: %v", got)
	}
	if got := flac["TRACKTOTAL"]; !reflect.DeepEqual(got, []string{"12"}) {
		t.Errorf("flac total: %v", got)
	}
}

func TestOnlyNamedFieldsChange(t *testing.T) {
	changes := changesFor("flac", nil, []string{"comment"}, map[string][]string{"comment": {" a ", "", "b"}, "title": {"x"}})
	want := map[string][]string{"COMMENT": {"a b"}, "DESCRIPTION": {}}
	if !reflect.DeepEqual(changes, want) {
		t.Errorf("got %v", changes)
	}
}

func TestAnAliasIsRead(t *testing.T) {
	got := fieldsOf("flac", map[string][]string{"YEAR": {"1999"}, "TOTALTRACKS": {"9"}})
	want := map[string][]string{"date": {"1999"}, "trackTotal": {"9"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}
