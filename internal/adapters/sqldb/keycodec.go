package sqldb

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// typedValue keeps the Go type of keyset values across a JSON round trip so
// that, e.g., a timestamptz key is re-bound as time.Time and int64 keys don't
// lose precision through float64.
type typedValue struct {
	T string `json:"t"`
	V string `json:"v,omitempty"`
}

// EncodeValues serialises scanned key values into a stable JSON form.
func EncodeValues(vals []any) (string, error) {
	out := make([]typedValue, len(vals))
	for i, v := range vals {
		switch x := v.(type) {
		case nil:
			out[i] = typedValue{T: "null"}
		case int64:
			out[i] = typedValue{T: "int", V: strconv.FormatInt(x, 10)}
		case int32:
			out[i] = typedValue{T: "int", V: strconv.FormatInt(int64(x), 10)}
		case int:
			out[i] = typedValue{T: "int", V: strconv.Itoa(x)}
		case float64:
			out[i] = typedValue{T: "float", V: strconv.FormatFloat(x, 'g', -1, 64)}
		case bool:
			out[i] = typedValue{T: "bool", V: strconv.FormatBool(x)}
		case string:
			out[i] = typedValue{T: "string", V: x}
		case []byte:
			out[i] = typedValue{T: "bytes", V: base64.StdEncoding.EncodeToString(x)}
		case time.Time:
			out[i] = typedValue{T: "time", V: x.Format(time.RFC3339Nano)}
		default:
			return "", fmt.Errorf("unsupported key type %T", v)
		}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

// DecodeValues reverses EncodeValues.
func DecodeValues(s string) ([]any, error) {
	var in []typedValue
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		return nil, fmt.Errorf("decode key cursor: %w", err)
	}
	out := make([]any, len(in))
	for i, tv := range in {
		var err error
		switch tv.T {
		case "null":
			out[i] = nil
		case "int":
			out[i], err = strconv.ParseInt(tv.V, 10, 64)
		case "float":
			out[i], err = strconv.ParseFloat(tv.V, 64)
		case "bool":
			out[i], err = strconv.ParseBool(tv.V)
		case "string":
			out[i] = tv.V
		case "bytes":
			out[i], err = base64.StdEncoding.DecodeString(tv.V)
		case "time":
			out[i], err = time.Parse(time.RFC3339Nano, tv.V)
		default:
			err = fmt.Errorf("unknown type tag %q", tv.T)
		}
		if err != nil {
			return nil, fmt.Errorf("decode key cursor[%d]: %w", i, err)
		}
	}
	return out, nil
}
