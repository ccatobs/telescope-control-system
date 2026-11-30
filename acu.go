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

// FailureReset needs to be called after an e-stop is triggered and reset.
func (acu *ACU) FailureReset() error {
	return acu.command2("DataSets.CmdGeneralTransfer", "Failure+Reset")
}

// Reboot reboots the ACU.
func (acu *ACU) Reboot() error {
	return acu.command2("DataSets.CmdGeneralTransfer", "ACU+Reboot")
}
