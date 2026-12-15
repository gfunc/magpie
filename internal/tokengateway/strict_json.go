package tokengateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

func decodeExactJSON(raw []byte, dst any, present map[string]bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := checkJSONValue(dec, reflect.TypeOf(dst).Elem(), present); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON data")
		}
		return fmt.Errorf("trailing JSON data: %w", err)
	}
	return json.Unmarshal(raw, dst)
}

func checkJSONValue(dec *json.Decoder, shape reflect.Type, seen map[string]bool) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if shape.Kind() == reflect.Pointer {
		shape = shape.Elem()
	}
	switch tok {
	case json.Delim('{'):
		if shape.Kind() != reflect.Struct {
			return fmt.Errorf("unexpected JSON object for %s", shape)
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		for dec.More() {
			name, err := dec.Token()
			if err != nil {
				return err
			}
			key := name.(string)
			if seen[key] {
				return fmt.Errorf("duplicate member %q", key)
			}
			var field reflect.Type
			for i := 0; i < shape.NumField(); i++ {
				f := shape.Field(i)
				tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if f.IsExported() && tag != "" && tag != "-" && tag == key {
					field = f.Type
					break
				}
			}
			if field == nil {
				return fmt.Errorf("unknown field %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(dec, field, nil); err != nil {
				return err
			}
		}
	case json.Delim('['):
		if shape.Kind() != reflect.Slice {
			return fmt.Errorf("unexpected JSON array for %s", shape)
		}
		for dec.More() {
			if err := checkJSONValue(dec, shape.Elem(), nil); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token()
	return err
}
