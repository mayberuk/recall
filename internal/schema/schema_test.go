package schema

import (
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

// A turn is read into a buffer that is used again, so a clone with any field
// still in it changes under whoever kept it.
func TestACloneBorrowsNothing(t *testing.T) {
	var lent Turn
	var bufs [][]byte
	v := reflect.ValueOf(&lent).Elem()
	for i := range v.NumField() {
		if v.Field(i).Kind() != reflect.String {
			t.Fatalf("field %s is not text; say here how it is cloned", v.Type().Field(i).Name)
		}
		b := []byte(strings.ToLower(v.Type().Field(i).Name))
		bufs = append(bufs, b)
		v.Field(i).SetString(unsafe.String(&b[0], len(b)))
	}
	kept := reflect.ValueOf(lent.Clone())
	for _, b := range bufs {
		clear(b)
	}
	for i := range kept.NumField() {
		name := kept.Type().Field(i).Name
		if got := kept.Field(i).String(); got != strings.ToLower(name) {
			t.Errorf("%s reads %q once the buffer is used again", name, got)
		}
	}
}

func TestOnlyAnUnknownAuthorIsSpelledOut(t *testing.T) {
	for author, want := range map[Author]string{
		AuthorUnknown:   "unknown sender",
		AuthorHuman:     "human",
		AuthorAssistant: "assistant",
		AuthorAgent:     "agent",
		AuthorSystem:    "system",
	} {
		if got := author.Label(); got != want {
			t.Errorf("%s is shown as %q, want %q", author, got, want)
		}
	}
}
