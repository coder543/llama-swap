package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"gopkg.in/yaml.v3"
)

// TestConfig_ExampleMatchesSchema validates that docs/config.example.yaml
// conforms to docs/config-schema.json.
func TestConfig_ExampleMatchesSchema(t *testing.T) {
	const examplePath = "../../docs/config.example.yaml"

	exampleBytes, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("reading %s: %v", examplePath, err)
	}

	if err := resolveConfigSchema(t).Validate(configSchemaInstance(t, exampleBytes)); err != nil {
		t.Fatalf("config.example.yaml does not match config-schema.json:\n%v", err)
	}
}

func TestConfigSchema_CapacityRequiresModelMemory(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{name: "dynamic capacity accepts omitted hints", yaml: `
models:
  a: {cmd: llama-server}
  b: {cmd: mlx-serve, memory: 40}
matrix: {capacity: 60, dynamicMemory: true}
`},
		{name: "canonical dynamic capacity accepts omitted hints", yaml: `
models:
  a: {cmd: llama-server}
routing:
  router:
    use: matrix
    settings:
      matrix: {capacity: 60, dynamicMemory: true}
`},
		{name: "static capacity rejects zero hints", yaml: `
models: {a: {cmd: echo, memory: 0}}
matrix: {capacity: 60}
`, wantErr: true},
		{
			name: "legacy capacity missing memory",
			yaml: `
models:
  a:
    cmd: echo a
    memory: 10
  b:
    cmd: echo b
matrix:
  capacity: 20
`,
			wantErr: true,
		},
		{
			name: "legacy capacity all models have memory",
			yaml: `
models:
  a:
    cmd: echo a
    memory: 10
  b:
    cmd: echo b
    memory: 10
matrix:
  capacity: 20
`,
		},
		{
			name: "canonical active capacity missing memory",
			yaml: `
models:
  a:
    cmd: echo a
routing:
  router:
    use: matrix
    settings:
      matrix:
        capacity: 20
`,
			wantErr: true,
		},
		{
			name: "canonical active capacity all models have memory",
			yaml: `
models:
  a:
    cmd: echo a
    memory: 10
routing:
  router:
    use: matrix
    settings:
      matrix:
        capacity: 20
`,
		},
		{
			name: "canonical inactive capacity does not require memory",
			yaml: `
models:
  a:
    cmd: echo a
routing:
  router:
    use: group
    settings:
      matrix:
        capacity: 20
`,
		},
		{
			name: "canonical set matrix does not require memory",
			yaml: `
models:
  a:
    cmd: echo a
routing:
  router:
    use: matrix
    settings:
      matrix:
        sets:
          default: a
`,
		},
	}

	resolved := resolveConfigSchema(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := resolved.Validate(configSchemaInstance(t, []byte(tt.yaml)))
			if tt.wantErr && err == nil {
				t.Fatal("schema validation succeeded, want missing memory error")
			}
			if tt.wantErr && !strings.Contains(err.Error(), "memory") {
				t.Fatalf("schema validation failed for an unexpected reason: %v", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("schema validation failed: %v", err)
			}
		})
	}
}

func resolveConfigSchema(t *testing.T) *jsonschema.Resolved {
	t.Helper()

	const schemaPath = "../../docs/config-schema.json"
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("reading %s: %v", schemaPath, err)
	}

	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatalf("unmarshalling schema: %v", err)
	}

	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{
		BaseURI: "https://github.com/mostlygeek/llama-swap/",
	})
	if err != nil {
		t.Fatalf("resolving schema: %v", err)
	}
	return resolved
}

func configSchemaInstance(t *testing.T, yamlBytes []byte) any {
	t.Helper()

	// Convert YAML to a JSON-like value so numbers and keys match what the
	// validator expects.
	var yamlValue any
	if err := yaml.Unmarshal(yamlBytes, &yamlValue); err != nil {
		t.Fatalf("unmarshalling config yaml: %v", err)
	}
	jsonBytes, err := json.Marshal(yamlValue)
	if err != nil {
		t.Fatalf("converting config to json: %v", err)
	}
	var instance any
	if err := json.Unmarshal(jsonBytes, &instance); err != nil {
		t.Fatalf("unmarshalling config json: %v", err)
	}
	return instance
}

// TestConfig_SchemaChecksMonitorSettings checks that config-schema.json
// validates a monitor's settings against the monitor named in `use`.
func TestConfig_SchemaChecksMonitorSettings(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}

	validate := func(monitor string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},"performance":{"monitors":[`+monitor+`]}}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`{"use":"sysmon"}`,
		`{"use":"sysmon","settings":null}`,
		`{"use":"lactd","settings":{"socket":"/run/lactd.sock","every":"30s"}}`,
		`{"use":"nvidia-smi","settings":{"path":"/usr/bin/nvidia-smi","disableIdlePause":true}}`,
		`{"use":"sysfs"}`,
		`{"use":"xpu-smi","settings":{"path":"/usr/bin/xpu-smi"}}`,
		`{"use":"testdata-smi","settings":{"gpus":4,"scenario":"split","omit":["gpu.fan"],"backfill":false}}`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`{"use":"nope"}`,
		`{"settings":{}}`,
		`{"use":"sysmon","settings":{"path":"/x"}}`,
		`{"use":"lactd","settings":{"path":"/x"}}`,
		`{"use":"rocm-smi","extra":1}`,
		`{"use":"sysfs","settings":{"path":"/x"}}`,
		`{"use":"xpu-smi","settings":{"device":"x"}}`,
		`{"use":"testdata-smi","settings":{"scenario":"busy"}}`,
		`{"use":"testdata-smi","settings":{"gpus":17}}`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a schema error", bad)
		}
	}
}

// TestConfig_SchemaChecksAuthHooks checks that config-schema.json validates
// an auth hook's settings against the hook named in `use`, and refuses auth
// next to a non-empty apiKeys.
func TestConfig_SchemaChecksAuthHooks(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}

	validate := func(doc string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},`+doc+`}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`"auth":[{"use":"allow"}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k1","${env.KEY}"]}},{"use":"allow"}]`,
		`"auth":[{"use":"anonymous"}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":[]}}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":["inference",{"model":"small"}]}},{"use":"apiKeys","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k1"]}}],"apiKeys":[]`,
		`"apiKeys":["k1"]`,
		`"auth":null`,
		`"auth":null,"apiKeys":["k1"]`,
		`"auth":[{"use":"authFile","settings":{"path":"/etc/llama-swap/auth.yaml"}},{"use":"apiKeys","settings":{"keys":["k1"]}}]`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`"auth":[]`,
		`"auth":[{"use":"oauth"}]`,
		`"auth":[{"settings":{}}]`,
		`"auth":[{"use":"allow","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"anonymous","settings":{"keys":["k1"]}}]`,
		`"auth":[{"use":"anonymous","settings":{"grants":["root"]}}]`,
		`"auth":[{"use":"apiKeys"}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":[]}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["a b"]}}]`,
		`"auth":[{"use":"keysFromFile","settings":{"path":"/x"}}]`,
		`"auth":[{"use":"apiKeys","settings":{"keys":["k"],"path":"/x"}}]`,
		`"auth":[{"use":"allow"}],"apiKeys":["k1"]`,
		`"auth":[{"use":"authFile"}]`,
		`"auth":[{"use":"authFile","settings":{}}]`,
		`"auth":[{"use":"authFile","settings":{"path":""}}]`,
		`"auth":[{"use":"authFile","settings":{"path":"/x","keys":["k"]}}]`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a validation error", bad)
		}
	}
}

// TestConfig_SchemaChecksGrantHooks checks that config-schema.json validates
// a grant hook's settings against the hook named in `use`.
func TestConfig_SchemaChecksGrantHooks(t *testing.T) {
	schemaBytes, err := os.ReadFile("../../docs/config-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaBytes, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
	if err != nil {
		t.Fatal(err)
	}
	validate := func(doc string) error {
		var instance any
		if err := json.Unmarshal([]byte(`{"models":{},"grants":[`+doc+`]}`), &instance); err != nil {
			t.Fatal(err)
		}
		return resolved.Validate(instance)
	}

	for _, ok := range []string{
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":["operator"]}`,
		`{"use":"keyName","settings":{"names":["ci-*"]},"grants":[{"allowHeaderFlag":"no-capture"}]}`,
		`{"use":"keyName","settings":{"names":["ci-*"]},"grants":["skipCapture"]}`,
		`{"use":"header","settings":{"name":"X-Team"},"grants":[{"model":"research/**"}]}`,
		`{"use":"header","settings":{"name":"X-Team","values":["a"]},"grants":["upstream"]}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a) | sourceIP(10.0.0.0/8)","grants":["inference"]}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)","grants":["inference"]}]},"grants":[]}`,
		`{"use":"tailcatNode","settings":{"nodes":["*","nodekey:abababababababababababababababababababababababababababababababab"]},"grants":["operator"]}`,
	} {
		if err := validate(ok); err != nil {
			t.Errorf("%s: unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{
		`{"use":"geoip","settings":{},"grants":["operator"]}`,
		`{"use":"sourceIP","grants":["operator"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]}}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"],"grants":["operator"]}}`,
		`{"use":"sourceIP","settings":{"cidrs":[]},"grants":["operator"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":["root"]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"]},"grants":[]}`,
		`{"use":"sourceIP","settings":{"cidrs":["10.0.0.0/8"],"names":["a"]},"grants":["operator"]}`,
		`{"use":"keyName","settings":{"names":["a"]},"grants":[{"allowHeaderFlag":"No-Capture"}]}`,
		`{"use":"keyName","settings":{"names":["a"]},"grants":[{"model":"a","allowHeaderFlag":"b"}]}`,
		`{"use":"header","settings":{},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":[]},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":["nodekey:AB"]},"grants":["operator"]}`,
		`{"use":"tailcatNode","settings":{"nodes":["*"]}}`,
		`{"use":"rules","settings":{"rules":[]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)"}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"","grants":["operator"]}]}}`,
		`{"use":"rules","settings":{"rules":[{"when":"keyName(a)","grants":["inference"]}]},"grants":["operator"]}`,
	} {
		if err := validate(bad); err == nil {
			t.Errorf("%s: expected a validation error", bad)
		}
	}
}
