package callbacks

import (
	"reflect"
	"strings"
	"testing"
)

// Fields yields every URL of CallbackURLs, under its JSON name, as a pointer into the
// value: a field added to the struct and not to Fields would escape every allowlist check
// that loops over it.
func TestCallbackURLsFieldsCoverEveryField(t *testing.T) {
	var u CallbackURLs
	got := map[string]*string{}
	for name, p := range u.Fields() {
		got[name] = p
	}
	rt, rv := reflect.TypeFor[CallbackURLs](), reflect.ValueOf(&u).Elem()
	if len(got) != rt.NumField() {
		t.Fatalf("Fields yields %d URLs, the struct has %d", len(got), rt.NumField())
	}
	for i := range rt.NumField() {
		name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		p, ok := got[name]
		if !ok || p != rv.Field(i).Addr().Interface().(*string) {
			t.Errorf("field %s (%q) not yielded as a pointer to itself", rt.Field(i).Name, name)
		}
	}
}
