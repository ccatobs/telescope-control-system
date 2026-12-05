package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ccatobs/antenna-control-unit/datasets"
)

const (
	minDurationBetweenCommands = 10 * time.Millisecond

	clientTimeout = 2000 * time.Millisecond
)

// ACU manages communication with the ACU.
type ACU struct {
	Addr        string
	MonitorAddr string
	AdminAddr   string
	client      *http.Client
	commandMu   sync.Mutex // serializes commands
	lastCommand time.Time
}

// NewACU returns a new connection to host.
func NewACU(host, port, monitorPort, adminPort string) *ACU {
	addr := fmt.Sprintf("%s:%s", host, port)
	monitorAddr := fmt.Sprintf("%s:%s", host, monitorPort)
	adminAddr := fmt.Sprintf("%s:%s", host, adminPort)
	return &ACU{
		Addr:        addr,
		MonitorAddr: monitorAddr,
		AdminAddr:   adminAddr,
		client: &http.Client{
			Timeout: clientTimeout,
		},
	}
}

func (acu *ACU) do(req *http.Request) ([]byte, error) {
	start := time.Now()
	resp, err := acu.client.Do(req)
	if err != nil {
		// the request failed before a complete response header arrived
		return nil, fmt.Errorf("%s %s: no response after %v (request Content-Length %d): %w",
			req.Method, req.URL.RequestURI(), time.Since(start), req.ContentLength, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		// the response header arrived, but the body was cut short
		return nil, fmt.Errorf("%s %s: reading response body after %v (status %q, Content-Length %d, read %d bytes: %q): %w",
			req.Method, req.URL.RequestURI(), time.Since(start), resp.Status, resp.ContentLength, len(b), truncate(b, 200), err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", resp.Status)
	}
	if strings.HasPrefix(string(b), "Failed:") {
		return nil, fmt.Errorf("%s", string(b))
	}
	return b, nil
}

// truncate returns at most the first n bytes of b, for logging.
func truncate(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

func (acu *ACU) newRequest(method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, path, body)
	req.Host = acu.Addr
	req.URL.Host = acu.Addr
	req.URL.Scheme = "http"
	return req, err
}

func (acu *ACU) newMonitorGetRequest(path string) (*http.Request, error) {
	req, err := http.NewRequest("GET", path, nil)
	req.Host = acu.MonitorAddr
	req.URL.Host = acu.MonitorAddr
	req.URL.Scheme = "http"
	return req, err
}

func (acu *ACU) newAdminRequest(method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, path, body)
	req.Host = acu.AdminAddr
	req.URL.Host = acu.AdminAddr
	req.URL.Scheme = "http"
	return req, err
}

func (acu *ACU) get(path string) ([]byte, error) {
	slog.Info(fmt.Sprintf("ACU: GET %s", path))
	req, err := acu.newRequest("GET", path, nil)
	if err != nil {
		return nil, err
	}
	return acu.doCommand(req)
}

func (acu *ACU) getMonitor(path string) ([]byte, error) {
	req, err := acu.newMonitorGetRequest(path)
	if err != nil {
		return nil, err
	}
	return acu.do(req)
}

func (acu *ACU) post(path, contentType string, body io.Reader) ([]byte, error) {
	slog.Info("ACU: POST", "path", path)
	req, err := acu.newRequest("POST", path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return acu.doCommand(req)
}

func (acu *ACU) postAdminValues(path string, values url.Values) ([]byte, error) {
	body := strings.NewReader(values.Encode())
	req, err := acu.newAdminRequest("POST", path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return acu.doCommand(req)
}

// doCommand sends a command request. Commands are sent one at a time,
// since the ACU may drop overlapping connections, and are spaced
// at least minDurationBetweenCommands apart.
func (acu *ACU) doCommand(req *http.Request) ([]byte, error) {
	acu.commandMu.Lock()
	defer acu.commandMu.Unlock()

	// don't send commands too quickly
	dt := minDurationBetweenCommands - time.Since(acu.lastCommand)
	if dt > 0 {
		slog.Debug("sendCommand", "sleep", dt)
		time.Sleep(dt)
	}
	acu.lastCommand = time.Now()
	return acu.do(req)
}

func (acu *ACU) sendCommand(url string) error {
	_, err := acu.get(url)
	return err
}

func (acu *ACU) command2(id, cmd string) error {
	return acu.sendCommand("/Command?identifier=" + id + "&command=" + cmd)
}

func (acu *ACU) command3(id, cmd, param string) error {
	return acu.sendCommand("/Command?identifier=" + id + "&command=" + cmd + "&parameter=" + param)
}

// DatasetGet fetches a dataset.
func (acu *ACU) DatasetGet(name string, d interface{}) error {
	b, err := acu.getMonitor("/Values?identifier=DataSets." + name + "&format=Binary")
	if err != nil {
		return err
	}
	return decodeDataset(name, b, d)
}

// decodeDataset decodes b into d, requiring that b be exactly the size of d.
func decodeDataset(name string, b []byte, d any) error {
	n, err := binary.Decode(b, binary.LittleEndian, d)
	if err != nil {
		return fmt.Errorf("dataset %s: %w", name, err)
	}
	if n != len(b) {
		return fmt.Errorf("dataset %s: got %d bytes, expected %d", name, len(b), n)
	}
	return nil
}

// ValuesGet fetches the actual values of an ACU module, as JSON.
// The identifier must already be query-escaped (e.g. "Tiltmeter+Az").
func (acu *ACU) ValuesGet(identifier string) ([]byte, error) {
	return acu.getMonitor("/Values?identifier=" + identifier + "&type=Actual&format=JSON")
}

func newDataset[T any]() any { return new(T) }

// acuDatasets maps dataset names to constructors for their records.
var acuDatasets = map[string]func() any{
	"BusStations":                   newDataset[datasets.BusStations],
	"CmdPointingCorrection":         newDataset[datasets.CmdPointingCorrection],
	"CmdSPEMParameter":              newDataset[datasets.CmdSPEMParameter],
	"CmdSectorScanParameters":       newDataset[datasets.CmdSectorScanParameters],
	"CmdStarTrackTransfer":          newDataset[datasets.CmdStarTrackTransfer],
	"CmdTimePositionOffsetTransfer": newDataset[datasets.CmdTimePositionOffsetTransfer],
	"CmdTimePositionTransfer":       newDataset[datasets.CmdTimePositionTransfer],
	"CmdTwoLineTransfer":            newDataset[datasets.CmdTwoLineTransfer],
	"CmdWeatherStation":             newDataset[datasets.CmdWeatherStation],
	"HVAC":                          newDataset[datasets.HVAC],
	"Lubrication":                   newDataset[datasets.Lubrication],
	"SelfTest":                      newDataset[datasets.SelfTest],
	"SelftestInterfaceInput":        newDataset[datasets.SelftestInterfaceInput],
	"Shutter":                       newDataset[datasets.Shutter],
	"StatusCCatDetailed8100":        newDataset[datasets.StatusCCatDetailed8100],
	"StatusDetailedFaults":          newDataset[datasets.StatusDetailedFaults],
	"StatusExtra8100":               newDataset[datasets.StatusExtra8100],
	"StatusGeneral8100":             newDataset[datasets.StatusGeneral8100],
	"SunAvoidance":                  newDataset[datasets.SunAvoidance],
}

// ModeSet changes the mode.
func (acu *ACU) ModeSet(mode string) error {
	switch mode {
	case "Stop":
		return acu.command2("DataSets.CmdModeTransfer", "Stop")
	case "Preset", "ProgramTrack", "Rate", "SurvivalMode", "StarTrack", "MoonTrack", "SectorScan", "Stow", "UnStow":
		return acu.command3("DataSets.CmdModeTransfer", "SetAzElMode", mode)
	}
	return fmt.Errorf("ModeSet: bad mode: %s", mode)
}

// StatusGeneral8100Get fetches the StatusGeneral8100 dataset.
func (acu *ACU) StatusGeneral8100Get(record *datasets.StatusGeneral8100) error {
	b, err := acu.getMonitor("/Values?identifier=DataSets.StatusGeneral8100&format=Binary")
	if err != nil {
		return err
	}
	return decodeDataset("StatusGeneral8100", b, record)
}

// PresetPositionSet sets the preset position.
func (acu *ACU) PresetPositionSet(azimuth, elevation float64) error {
	return acu.command3("DataSets.CmdAzElPositionTransfer", "Set+Azimuth+Elevation", fmt.Sprintf("%g|%g", azimuth, elevation))
}

// ProgramTrackClear clears the program track queue.
func (acu *ACU) ProgramTrackClear() error {
	return acu.command2("DataSets.CmdTimePositionTransfer", "Clear+Stack")
}

// ProgramTrackAdd appends points to the program track queue.
func (acu *ACU) ProgramTrackAdd(points []datasets.TimePositionTransfer) error {
	if len(points) == 0 {
		return fmt.Errorf("ProgramTrackAdd: no points")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("upload", "TCS")
	if err != nil {
		return err
	}
	for _, point := range points {
		point.WriteSSV(part)
	}
	part.Write([]byte("\r\n"))
	err = writer.Close()
	if err != nil {
		return err
	}
	size := body.Len()
	first, last := points[0], points[len(points)-1]
	slog.Debug("ProgramTrackAdd: uploading", "points", len(points), "bytes", size,
		"first", fmt.Sprintf("%03d %.3f", first.Day, first.TimeOfDay),
		"last", fmt.Sprintf("%03d %.3f", last.Day, last.TimeOfDay))
	_, err = acu.post("/UploadPtStack?type=FileMultipart", writer.FormDataContentType(), &body)
	if err != nil {
		return fmt.Errorf("ProgramTrackAdd: uploading %d points (%d bytes, day %03d %.3f to %03d %.3f): %w",
			len(points), size, first.Day, first.TimeOfDay, last.Day, last.TimeOfDay, err)
	}
	var details datasets.StatusCCatDetailed8100
	err = acu.DatasetGet("StatusCCatDetailed8100", &details)
	if err != nil {
		return fmt.Errorf("ProgramTrackAdd: checking status after upload: %w", err)
	}
	if details.StartOfProgramTrackTooEarly {
		return fmt.Errorf("ProgramTrackAdd: StartOfProgramTrackTooEarly")
	}
	if details.ProgramTrackPositionFailure {
		return fmt.Errorf("ProgramTrackAdd: ProgramTrackPositionFailure")
	}
	return nil
}

// ProgramTrackGet gets the current program track queue.
func (acu *ACU) ProgramTrackGet(points *[]datasets.TimePositionTransfer) error {
	b, err := acu.getMonitor("/GetPtStack")
	if err != nil {
		return err
	}
	r := bytes.NewReader(b)
	slice := *points
	for {
		var point datasets.TimePositionTransfer
		err = (&point).ReadSSV(r)
		if err != nil {
			break
		}
		slice = append(slice, point)
	}
	*points = slice
	return err
}

// formatFloat formats x without an exponent, since a '+' in a URL query decodes as a space.
func formatFloat(x float64) string {
	return strconv.FormatFloat(x, 'f', -1, 64)
}

// SPEMParameterSet sets a parameter of the systematic pointing error model,
// e.g. name="IA". Units are [mdeg], except "LEL_velocity" which is [deg/s].
// ACU Extension ICD v1.4, section 2.5.2.
func (acu *ACU) SPEMParameterSet(name string, value float64) error {
	cmd := "Set+Spem_" + name
	if name == "LEL_velocity" {
		cmd = "Set+LEL_velocity"
	}
	return acu.command3("DataSets.CmdSPEMParameter", cmd, formatFloat(value))
}

// ShutterClose closes the shutter.
func (acu *ACU) ShutterClose() error {
	return acu.command2("SetShutter", "Close")
}

// ShutterOpen opens the shutter.
func (acu *ACU) ShutterOpen() error {
	return acu.command2("SetShutter", "Open")
}

// SunAvoidanceDisable disables sun avoidance.
func (acu *ACU) SunAvoidanceDisable() error {
	return acu.command2("SetSunAvoidance", "Disable")
}

// SunAvoidanceEnable enables sun avoidance.
func (acu *ACU) SunAvoidanceEnable() error {
	return acu.command2("SetSunAvoidance", "Enable")
}

// PositionBroadcastEnable enables the 200Hz position broadcast UDP stream.
func (acu *ACU) PositionBroadcastEnable(host string, port int) error {
	data := url.Values{}
	data.Set("name", "Destination")
	data.Set("value", host)
	_, err := acu.postAdminValues("/?Module=Services.PositionBroadcast&Chapter=1", data)
	if err != nil {
		return err
	}

	data = url.Values{}
	data.Set("name", "Port")
	data.Set("value", strconv.Itoa(port))
	_, err = acu.postAdminValues("/?Module=Services.PositionBroadcast&Chapter=1", data)
	if err != nil {
		return err
	}

	data = url.Values{}
	data.Set("Command", "Enable")
	_, err = acu.postAdminValues("/?Module=Services.PositionBroadcast&Chapter=3", data)
	if err != nil {
		return err
	}

	return nil
}

// acuModuleCommands lists, by module, the commands that ModuleCommand may send,
// and the names of the fields each takes (nil for none). These are the links
// on a module's "Commands" tab in the ACU's web interface; a command's fields
// are the inputs of the form its link shows. Some of these move the telescope
// (e.g. "MoveElToNB") or disable a safety system ("Disable SAS").
// Commands which change the ACU's configuration (e.g. SetParameter) or
// duplicate a TCS endpoint (e.g. reboot, modes) are deliberately left out.
var acuModuleCommands = map[string]map[string][]string{
	"Antenna.Corrections.SlaLib Refraction": {
		"Disable": nil,
		"Enable":  nil,
	},
	"Antenna.Corrections.Spem": {
		"Disable": nil,
		"Enable":  nil,
	},
	"Antenna.Corrections.Tiltmeter Az": {
		"Disable": nil,
		"Enable":  nil,
	},
	"Antenna.Corrections.Tiltmeter El": {
		"Disable": nil,
		"Enable":  nil,
	},
	"Antenna.Services.IdleStow": {
		"IdleStowDisable": nil,
		"IdleStowEnable":  nil,
		"RestartIdleTime": nil,
	},
	"Antenna.Services.Shutter": {
		"MoveElToNB":       nil,
		"ShutterClose":     nil,
		"ShutterCloseStow": nil,
		"ShutterOpen":      nil,
	},
	"Antenna.Services.Statistics": {
		"Clear Azimuth Current Motor 1":      nil,
		"Clear Azimuth Position Error":       nil,
		"Clear Azimuth Sky Position Error":   nil,
		"Clear Azimuth Torque Motor 1":       nil,
		"Clear CoRotator Deviation Error":    nil,
		"Clear CoRotator Position Error":     nil,
		"Clear CoRotator Sky Position Error": nil,
		"Clear Elevation Position Error":     nil,
		"Clear Elevation Sky Position Error": nil,
	},
	"DataSets.CmdWeatherStation": {
		"Set AirPressure":                              {"Press"},
		"Set RelativeHumidity":                         {"Humi"},
		"Set Temperature":                              {"Temp"},
		"Switch off use Ambient Temperature in Local":  nil,
		"Switch off use Ambient Temperature in Remote": nil,
		"Switch on use Ambient Temperature in Local":   nil,
		"Switch on use Ambient Temperature in Remote":  nil,
	},
	"DataSets.HVAC": {
		"Set Speed Fan Yoke Arm A Instrument Space":           {"Speed"},
		"Set Speed Fan Yoke Arm B":                            {"Speed"},
		"Set Speed Fan Yoke Traverse A Electronic Space":      {"Speed"},
		"Set Speed Fan Yoke Traverse B Process Space":         {"Speed"},
		"Set Speed Fan Yoke Traverse M Servo Space":           {"Speed"},
		"Set Temperature Yoke Traverse":                       {"Temp"},
		"Switch off Automatic":                                nil,
		"Switch off Booster El Housing":                       nil,
		"Switch off Booster Yoke Traverse A Electronic Space": nil,
		"Switch off Booster Yoke Traverse B Process Space":    nil,
		"Switch off Booster Yoke Traverse M Servo Space":      nil,
		"Switch off Fan El Housing":                           nil,
		"Switch off Fan Yoke Arm A Instrument Space":          nil,
		"Switch off Fan Yoke Arm B":                           nil,
		"Switch off Fan Yoke Traverse A Electronic Space":     nil,
		"Switch off Fan Yoke Traverse B Process Space":        nil,
		"Switch off Fan Yoke Traverse M Servo Space":          nil,
		"Switch off Heater":                                   nil,
		"Switch on Automatic":                                 nil,
		"Switch on Booster El Housing":                        nil,
		"Switch on Booster Yoke Traverse A Electronic Space":  nil,
		"Switch on Booster Yoke Traverse B Process Space":     nil,
		"Switch on Booster Yoke Traverse M Servo Space":       nil,
		"Switch on Fan El Housing":                            nil,
		"Switch on Fan Yoke Arm A Instrument Space":           nil,
		"Switch on Fan Yoke Arm B":                            nil,
		"Switch on Fan Yoke Traverse A Electronic Space":      nil,
		"Switch on Fan Yoke Traverse B Process Space":         nil,
		"Switch on Fan Yoke Traverse M Servo Space":           nil,
		"Switch on Heater":                                    nil,
	},
	"DataSets.Lubrication": {
		"Start Az Lubrication":   nil,
		"Start AzEl Lubrication": nil,
		"Start El Lubrication":   nil,
		"Stop Lubrication":       nil,
	},
	"DataSets.PowerDistribution": {
		"Switch off Lights Electronic Space":   nil,
		"Switch off Lights Instrument Space 1": nil,
		"Switch off Lights Instrument Space 2": nil,
		"Switch off Lights Process Space":      nil,
		"Switch off Main Lighting":             nil,
		"Switch off Q2006 DAPS 1":              nil,
		"Switch off Q2007 DAPS 2":              nil,
		"Switch off Q2008 DAPS 3":              nil,
		"Switch off Q2009 DAPS 4":              nil,
		"Switch off Q2010 DAPS 5":              nil,
		"Switch off Q2011 DAPS 6":              nil,
		"Switch off Q2012 DAPS 7":              nil,
		"Switch off Q2013 DAPS 8":              nil,
		"Switch on Lights Electronic Space":    nil,
		"Switch on Lights Instrument Space 1":  nil,
		"Switch on Lights Instrument Space 2":  nil,
		"Switch on Lights Process Space":       nil,
		"Switch on Main Lighting":              nil,
		"Switch on Q2006 DAPS 1":               nil,
		"Switch on Q2007 DAPS 2":               nil,
		"Switch on Q2008 DAPS 3":               nil,
		"Switch on Q2009 DAPS 4":               nil,
		"Switch on Q2010 DAPS 5":               nil,
		"Switch on Q2011 DAPS 6":               nil,
		"Switch on Q2012 DAPS 7":               nil,
		"Switch on Q2013 DAPS 8":               nil,
	},
	"DataSets.SelfTest": {
		"Abort Self Test":       nil,
		"Force Abort Self Test": nil,
		"Start Self Test":       nil,
	},
	"DataSets.Shutter": {
		"Move Elevation to survival on NB": nil,
		"ShutterClose":                     nil,
		"ShutterOpen":                      nil,
	},
	"DataSets.SunAvoidance": {
		"Confirm PLC time": nil,
		"Disable SAS":      nil,
		"Enable SAS":       nil,
	},
	"Root": {
		"AcknowledgeAllFaults": nil,
	},
}

// ModuleCommand sends an allowlisted command (see acuModuleCommands) to an
// ACU module, as if submitting its form on the module's "Commands" tab.
// values must hold exactly the command's fields.
func (acu *ACU) ModuleCommand(module, command string, values map[string]string) error {
	if err := checkModuleCommand(module, command, values); err != nil {
		return err
	}
	data := url.Values{}
	data.Set("Command", command)
	for name, v := range values {
		data.Set(name, v)
	}
	path := "/?Module=" + url.QueryEscape(module) + "&Chapter=3&Command"
	slog.Info("ACU: admin POST", "path", path, "values", data.Encode())
	_, err := acu.postAdminValues(path, data)
	return err
}

// checkModuleCommand checks that a command is allowlisted, and that values
// holds exactly its fields.
func checkModuleCommand(module, command string, values map[string]string) error {
	fields, ok := acuModuleCommands[module][command]
	if !ok {
		return fmt.Errorf("command not allowed: module %q, command %q", module, command)
	}
	for name := range values {
		if !slices.Contains(fields, name) {
			return fmt.Errorf("%s: %s: unknown field %q (fields: %q)", module, command, name, fields)
		}
	}
	data := url.Values{}
	data.Set("Command", command)
	for _, name := range fields {
		if _, ok := values[name]; !ok {
			return fmt.Errorf("%s: %s: missing field %q (fields: %q)", module, command, name, fields)
		}
	}
	return nil
}

// FailureReset needs to be called after an e-stop is triggered and reset.
func (acu *ACU) FailureReset() error {
	return acu.command2("DataSets.CmdGeneralTransfer", "Failure+Reset")
}

// Reboot reboots the ACU.
func (acu *ACU) Reboot() error {
	return acu.command2("DataSets.CmdGeneralTransfer", "ACU+Reboot")
}
