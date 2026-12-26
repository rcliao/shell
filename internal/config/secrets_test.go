package config

import (
	"reflect"
	"sort"
	"testing"
)

type fakeSecretStore struct{ data map[string]string }

func (f fakeSecretStore) Get(k string) (string, error) {
	if v, ok := f.data[k]; ok {
		return v, nil
	}
	return "", errNotFound
}
func (f fakeSecretStore) Set(k, v string) error { f.data[k] = v; return nil }
func (f fakeSecretStore) List() ([]string, error) {
	out := []string{}
	for k := range f.data {
		out = append(out, k)
	}
	return out, nil
}
func (f fakeSecretStore) Remove(k string) error { delete(f.data, k); return nil }
func (f fakeSecretStore) Close() error          { return nil }

var errNotFound = &notFoundErr{}

type notFoundErr struct{}

func (*notFoundErr) Error() string { return "not found" }

// secretNames lists the names only: a failure message must never print a value,
// which could be a real key from the machine running the test.
func secretNames(m map[string]string) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func TestManagedNamesAndPassthrough(t *testing.T) {
	old := globalSecretStore
	t.Cleanup(func() { globalSecretStore = old })
	globalSecretStore = nil
	if got := ManagedSecretNames(); got != nil {
		t.Fatalf("no store → nil, got %v", got)
	}

	globalSecretStore = fakeSecretStore{data: map[string]string{"GEMINI_API_KEY": "g", "TELEGRAM_BOT_TOKEN": "t"}}
	names := ManagedSecretNames()
	if len(names) != 2 {
		t.Fatalf("ManagedSecretNames = %v", names)
	}

	// Every default name falls back to the environment, so clear them all: a
	// real key set on the machine must not change the result.
	for _, name := range DefaultSecretPassthrough {
		t.Setenv(name, "")
	}
	t.Setenv("TAVILY_API_KEY", "from-env")
	var c Config // Passthrough nil → defaults
	got := c.SecretPassthrough()
	want := map[string]string{"GEMINI_API_KEY": "g", "TAVILY_API_KEY": "from-env"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SecretPassthrough: got names %v, want %v (store first, env fallback, unset absent); values are not printed", secretNames(got), secretNames(want))
	}

	c.Secrets.Passthrough = []string{"TELEGRAM_BOT_TOKEN"} // explicit list wins, even a bot token
	if got := c.SecretPassthrough(); got["TELEGRAM_BOT_TOKEN"] != "t" || len(got) != 1 {
		t.Fatalf("explicit passthrough: got names %v, want only TELEGRAM_BOT_TOKEN from the store", secretNames(got))
	}
	c.Secrets.Passthrough = []string{} // explicitly nothing
	if got := c.SecretPassthrough(); len(got) != 0 {
		t.Fatalf("empty passthrough must pass nothing, got names %v", secretNames(got))
	}
}
