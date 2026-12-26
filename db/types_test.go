package db

import "testing"

func TestMetadata_Scan(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		value   any
		wantErr bool
	}{
		"should read a JSON object from text":        {value: `{"key":"value"}`},
		"should read a JSON object from bytes":       {value: []byte(`{"key":"value"}`)},
		"should return the error of malformed text":  {value: `{"key":`, wantErr: true},
		"should return the error of malformed bytes": {value: []byte(`{"key":`), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var got Metadata
			err := got.Scan(test.value)
			if (err != nil) != test.wantErr {
				t.Fatalf("\nwanted error:\n%t\ngot:\n%v", test.wantErr, err)
			}
			if err == nil && got["key"] != "value" {
				t.Fatalf("\nwanted:\nkey = value\ngot:\n%v", got)
			}
		})
	}
}
