package protocol

import "testing"

func TestUsageReadHasNoProviderPayload(t *testing.T) {
	for _, data := range []string{
		`{"type":"usage.read","requestId":"1","url":"https://provider.test"}`,
		`{"type":"usage.read","requestId":"1","usage":{}}`,
		`{"type":"usage.read","requestId":"1","command":["login"]}`,
	} {
		if _, err := DecodeControl([]byte(data)); err == nil {
			t.Fatalf("accepted provider arguments: %s", data)
		}
	}
	if _, err := DecodeControl([]byte(`{"type":"usage.read","requestId":"1"}`)); err != nil {
		t.Fatal(err)
	}
}
