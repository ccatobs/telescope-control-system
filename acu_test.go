package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ccatobs/antenna-control-unit/datasets"
)

func TestDatasetsEncodable(t *testing.T) {
	for name, newRec := range acuDatasets {
		rec := newRec()
		if binary.Size(rec) <= 0 {
			t.Errorf("%s: not fixed-size", name)
		}
		// the ACU's JSON rendering (NaNs as null, coded values as names)
		if _, ok := rec.(json.Marshaler); !ok {
			t.Errorf("%s: no MarshalJSON", name)
		}
		if _, err := json.Marshal(rec); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDatasetGet(t *testing.T) {
	sent := datasets.Shutter{Time: 1.5, Year: 2026, ShutterOpen: true, DistanceToSun: 42}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if got := req.URL.Query().Get("identifier"); got != "DataSets.Shutter" {
			t.Errorf("identifier = %q", got)
		}
		var buf bytes.Buffer
		binary.Write(&buf, binary.LittleEndian, &sent)
		w.Write(buf.Bytes())
	}))
	defer srv.Close()

	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	acu := NewACU(host, port, port, port)
	rec := acuDatasets["Shutter"]()
	if err := acu.DatasetGet("Shutter", rec); err != nil {
		t.Fatal(err)
	}
	if got := *rec.(*datasets.Shutter); got != sent {
		t.Errorf("got %+v, want %+v", got, sent)
	}
}

func TestValuesGet(t *testing.T) {
	const body = `{"Mode": "Stop"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if got := q.Get("identifier"); got != "Antenna.Corrections.Tiltmeter Az" {
			t.Errorf("identifier = %q", got)
		}
		if got := q.Get("format"); got != "JSON" {
			t.Errorf("format = %q", got)
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()

	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	acu := NewACU(host, port, port, port)
	for _, id := range []string{"Antenna.Corrections.Tiltmeter+Az", "Antenna.Corrections.Tiltmeter%20Az"} {
		b, err := acu.ValuesGet(id)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != body {
			t.Errorf("%q: got %q, want %q", id, b, body)
		}
	}
}

func TestSPEMParameterSet(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		if id := q.Get("identifier"); id != "DataSets.CmdSPEMParameter" {
			t.Errorf("identifier = %q", id)
		}
		got = append(got, q.Get("command")+"="+q.Get("parameter"))
	}))
	defer srv.Close()

	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	tel := NewTelescope(NewACU(host, port, port, port))
	cmd := setSPEMCmd{"NPAE": 1e6, "IA": -0.25, "LEL_velocity": 1e-7}
	if err := cmd.Check(); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Start(t.Context(), tel); err != nil {
		t.Fatal(err)
	}
	want := []string{"Set Spem_IA=-0.25", "Set Spem_NPAE=1000000", "Set LEL_velocity=0.0000001"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// spemParams should match the fields of the CmdSPEMParameter dataset.
func TestSPEMParamsMatchDataset(t *testing.T) {
	var names []string
	typ := reflect.TypeFor[datasets.CmdSPEMParameter]()
	for i := range typ.NumField() {
		field := typ.Field(i).Name
		if name, ok := strings.CutPrefix(field, "Parameter"); ok {
			names = append(names, name)
		} else if field == "LELVelocity" {
			names = append(names, "LEL_velocity")
		}
	}
	if !slices.Equal(names, spemParams) {
		t.Errorf("dataset has %q, spemParams has %q", names, spemParams)
	}
}

// The ACU may drop overlapping command connections, so commands must be serialized.
func TestCommandsSerialized(t *testing.T) {
	var inflight, maxInflight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			m := maxInflight.Load()
			if n <= m || maxInflight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}))
	defer srv.Close()

	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	acu := NewACU(host, port, port, port)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := acu.ModeSet("Stop"); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if _, err := acu.post("/UploadPtStack", "text/plain", strings.NewReader("x")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if m := maxInflight.Load(); m != 1 {
		t.Errorf("%d commands in flight at once", m)
	}
}

func TestModuleCommand(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if ct := req.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("Content-Type = %q", ct)
		}
		b, _ := io.ReadAll(req.Body)
		got = append(got, req.Method+" "+req.URL.RequestURI()+" "+string(b))
	}))
	defer srv.Close()

	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	acu := NewACU(host, "1", "1", port) // only the admin port works
	for _, c := range []struct {
		module, command string
		values          map[string]string
	}{
		{"DataSets.PowerDistribution", "Switch off Main Lighting", nil},
		{"Antenna.Corrections.Tiltmeter Az", "Disable", nil},
		{"DataSets.CmdWeatherStation", "Set AirPressure", map[string]string{"Press": "1013.25"}},
	} {
		if err := acu.ModuleCommand(c.module, c.command, c.values); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"POST /?Module=DataSets.PowerDistribution&Chapter=3&Command Command=Switch+off+Main+Lighting",
		"POST /?Module=Antenna.Corrections.Tiltmeter+Az&Chapter=3&Command Command=Disable",
		"POST /?Module=DataSets.CmdWeatherStation&Chapter=3&Command Command=Set+AirPressure&Press=1013.25",
	}
	if !slices.Equal(got, want) {
		t.Errorf("sent\n%q\nwant\n%q", got, want)
	}

	// bad commands are never sent
	for _, c := range []struct {
		module, command string
		values          map[string]string
	}{
		{"DataSets.PowerDistribution", "SetParameter", nil},
		{"DataSets.PowerDistribution", "Switch off Main Lighting&Command=SetParameter", nil},
		{"DataSets.PowerDistribution", "Switch off Main Lighting", map[string]string{"Command": "SetParameter"}},
		{"DataSets.CmdGeneralTransfer", "ACU Reboot", nil},
		{"Antenna.Services.Shutter", "Enable", nil},
		{"DataSets.CmdModeTransfer", "Stop", nil},
		{"Root", "DisconnectAllModules", nil},
		{"DataSets.CmdWeatherStation", "Set AirPressure", nil},
		{"DataSets.CmdWeatherStation", "Set AirPressure", map[string]string{"Press": "1", "Temp": "2"}},
		{"DataSets.HVAC", "Set Temperature Yoke Traverse", map[string]string{"Speed": "1"}},
		{"", "", nil},
	} {
		if err := acu.ModuleCommand(c.module, c.command, c.values); err == nil {
			t.Errorf("%+v: no error", c)
		}
	}
	if len(got) != len(want) {
		t.Errorf("sent %d requests, want %d: %q", len(got), len(want), got)
	}
}

func TestModuleCommandsAllowlist(t *testing.T) {
	for module, cmds := range acuModuleCommands {
		if len(cmds) == 0 {
			t.Errorf("%s: no commands", module)
		}
		for c, fields := range cmds {
			if slices.Contains(fields, "Command") {
				t.Errorf("%s: %s: field named Command", module, c)
			}
			if fields == nil && (strings.HasPrefix(c, "Set") || strings.HasPrefix(c, "Save")) {
				t.Errorf("%s: %q may need a value or change configuration", module, c)
			}
		}
	}
}
