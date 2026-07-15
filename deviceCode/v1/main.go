package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/url"

	"github.com/adrianmo/go-nmea"
	"github.com/warthog618/go-gpiocdev"
	"periph.io/x/conn/v3/i2c"
	"periph.io/x/conn/v3/i2c/i2creg"
	"periph.io/x/host/v3"

	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/MichaelS11/go-dht"
	serial "go.bug.st/serial"
	"gopkg.in/yaml.v3"
)

/* ---------- Configs (added EMQX/MQTT fields) ---------- */

var CNF fileConfig

// Use an exported mirror for YAML decoding.
type fileConfig struct {
	DhtPinName                int    `yaml:"dhtPinName"`
	DhtRetry                  int    `yaml:"dhtRetry"`
	LedPinName                int    `yaml:"ledPinName"`
	DhtSensorType             string `yaml:"dhtSensorType"`
	PMPinName                 string `yaml:"PMPinName"`
	GPSPortName               string `yaml:"gpsPortName"`
	GPSPortNameAlt            string `yaml:"gpsPortNameAlt"`
	SendRateSecond            int    `yaml:"sendRateSecond"`
	PublicIPHTTPTimeoutSecond int    `yaml:"publicIPHTTPTimeoutSecond"`
	SpreadsheetID             string `yaml:"spreadsheetID"`
	SheetTab                  string `yaml:"sheetTab"`
	GoogleFormID              string `yaml:"googleFormID"`
	PayloadEntry              string `yaml:"payloadEntry"`

	// --- EMQX / MQTT ---
	DeviceID      string `yaml:"deviceID"`      // topic becomes: device/<deviceID>
	EMQXBrokerURL string `yaml:"emqxBrokerURL"` // e.g. "tcp://203.0.113.10:1883"
	EMQXUsername  string `yaml:"emqxUsername"`  // optional; leave blank if EMQX has no auth
	EMQXPassword  string `yaml:"emqxPassword"`  // optional

	// Timeouts in seconds. 0 means "use the built-in default" (see constants
	// below) so an unset config doesn't silently mean "wait forever".
	EMQXConnectTimeoutSecond int `yaml:"emqxConnectTimeoutSecond"`
	EMQXPublishTimeoutSecond int `yaml:"emqxPublishTimeoutSecond"`

	// --- SCD30 (CO2 + temp + humidity, I2C) ---
	Scd30Enabled             bool    `yaml:"scd30Enabled"`
	Scd30I2CBus              string  `yaml:"scd30I2CBus"`
	Scd30MeasureIntervalSec  int     `yaml:"scd30MeasureIntervalSec"`
	Scd30AmbientPressureMbar uint16  `yaml:"scd30AmbientPressureMbar"`
	Scd30TemperatureOffsetC  float64 `yaml:"scd30TemperatureOffsetC"`

	// --- SGP41 (VOC + NOx, I2C) ---
	Sgp41Enabled            bool   `yaml:"sgp41Enabled"`
	Sgp41I2CBus             string `yaml:"sgp41I2CBus"`
	Sgp41ConditioningSecond int    `yaml:"sgp41ConditioningSecond"`
}

/* ---------- main ---------- */

func main() {

	yamlFile, err := os.ReadFile("config.yaml") // Or ioutil.ReadFile("config.yaml")
	if err != nil {
		log.Fatalf("Error finding YAML: %v\n", err)
	}
	err = yaml.Unmarshal(yamlFile, &CNF)
	if err != nil {
		log.Fatalf("Error unmarshaling YAML: %v\n", err)
	}
	// todo:  add default config

	log.Printf("CNF: %+v", CNF)
	initLED()
	blinkOnce()

	// Init SDS011 (GetPMS7003Reader)
	// Ctrl-C / SIGTERM -> cancel context, stop ticker, clean exit
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Init the EMQX MQTT client once, up front. Connection happens with
	// auto-reconnect in the background, so PublishToEMQX() below will just
	// return an error on each call until the connection is established.
	mqttClient, mqttInitErr := InitEMQXClient()
	if mqttInitErr != nil {
		log.Printf("EMQX client init error (will retry via auto-reconnect): %v", mqttInitErr)
	}

	pmReader, pmConnectErr := GetPMS5003Reader(ctx)
	if pmConnectErr != nil {
		pmReader = func() (PMSATMData, error) {
			return PMSATMData{}, pmConnectErr
		}
		go func() {
			fmt.Println("Retry GetPMS5003Reader in a parallel thread ...")
			for {
				pmReader2, pmConnectErr2 := GetPMS5003Reader(ctx)
				if pmConnectErr2 == nil {
					pmReader = pmReader2
					return
				}
				time.Sleep(1 * time.Second)
			}
		}()
	}

	sysReader := GetSystemSnapshotReader()

	//getTemperatureHumidityReader, dhtConnectErr := GetTemperatureHumidityReader(ctx)
	//if dhtConnectErr != nil {
	//	getTemperatureHumidityReader = func() (HumidityTemperature, error) {
	//		return HumidityTemperature{}, dhtConnectErr
	//	}
	//	go func() {
	//		fmt.Println("Retry GetTemperatureHumidityReader in a parallel thread ...")
	//		for {
	//			getTemperatureHumidityReader2, dhtConnectErr2 := GetTemperatureHumidityReader(ctx)
	//			if dhtConnectErr2 == nil {
	//				getTemperatureHumidityReader = getTemperatureHumidityReader2
	//				return
	//			}
	//			time.Sleep(1 * time.Second)
	//		}
	//	}()
	//}

	getGPSReader, gpsConnectErr := GetGPSReaderActive(ctx)
	if gpsConnectErr != nil {
		getGPSReader = func() (GPSFix, error) {
			return GPSFix{}, gpsConnectErr
		}
		go func() {
			fmt.Println("Retry GetGPSReaderActive in a parallel thread ...")
			for {
				getGPSReader2, gpsConnectErr2 := GetGPSReaderActive(ctx)
				if gpsConnectErr2 == nil {
					getGPSReader = getGPSReader2
					return
				}
				time.Sleep(1 * time.Second)
			}
		}()
	}

	var scdReader func() (SCDData, error)
	if CNF.Scd30Enabled {
		var scdErr error
		scdReader, scdErr = GetSCD30Reader(ctx)
		if scdErr != nil {
			log.Printf("GetSCD30Reader init error: %v", scdErr)
			scdReader = func() (SCDData, error) {
				return SCDData{}, scdErr
			}
			go func() {
				fmt.Println("Retry GetSCD30Reader in a parallel thread ...")
				for {
					r2, e2 := GetSCD30Reader(ctx)
					if e2 == nil {
						scdReader = r2
						return
					}
					time.Sleep(2 * time.Second)
				}
			}()
		}
	}

	var sgp41Reader func() (SGP41Data, error)

	if CNF.Sgp41Enabled {

		var err error

		sgp41Reader, err = GetSGP41Reader(ctx)

		if err != nil {

			log.Printf("SGP41 init error: %v", err)

			sgp41Reader = func() (SGP41Data, error) {
				return SGP41Data{}, err
			}
		}
	}

	period := 5 * time.Second
	if CNF.SendRateSecond > 0 {
		period = time.Duration(CNF.SendRateSecond) * time.Second
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("shutting down...")
			if mqttClient != nil {
				mqttClient.Disconnect(250) // ms grace period
			}
			return
		case <-ticker.C:
			// Read sensors concurrently, then print one JSON line.
			now := time.Now().UTC()
			rec := LogLine{
				TS:       now.Format(time.RFC3339),
				TimeUnix: now.Unix(),
				Errors:   []string{},
			}

			lock := sync.Mutex{}
			addErr := func(module string, err error) {
				lock.Lock()
				defer lock.Unlock()
				rec.Errors = append(rec.Errors, fmt.Sprintf("%s:%s", module, err.Error()))
			}

			//dhtVal, dhtErr := getTemperatureHumidityReader()
			//if dhtErr != nil {
			//	addErr("DHT", dhtErr)
			//} else {
			//	rec.DHT = &dhtVal
			//}

			pmVal, pmErr := pmReader()
			if pmErr != nil {
				addErr("PM", pmErr)
			} else {
				rec.PM = &pmVal
			}

			gpsVal, gpsErr := getGPSReader()
			if gpsErr != nil {
				if strings.Contains(strings.ToLower(gpsErr.Error()), "port has been closed") {
					fmt.Println("GPS port has been closed, attempting to reconnect...")
					getGPSReader2, gpsConnectErr2 := GetGPSReaderActive(ctx)
					if gpsConnectErr2 == nil {
						getGPSReader = getGPSReader2
					}
				}
				addErr("GPS", gpsErr)
			} else {
				rec.GPS = &gpsVal
			}

			if CNF.Scd30Enabled && scdReader != nil {
				scdVal, scdErr := scdReader()
				if scdErr != nil {
					addErr("SCD30", scdErr)
				} else {
					rec.SCD = &scdVal
					temp = float64(scdVal.TempC)
					hum = float64(scdVal.Humidity)
				}
			}

			if CNF.Sgp41Enabled && sgp41Reader != nil {

				sgpVal, sgpValErr := sgp41Reader()

				if sgpValErr != nil {
					addErr("SGP41", sgpValErr)
				} else {
					rec.SGP41 = &sgpVal
				}
			}
			sysVal, sysErr := sysReader(ctx)
			if sysErr != nil {
				addErr("System", sysErr)
			} else {
				rec.Sys = &sysVal
			}

			fmt.Printf("Time duration to gather all sensors: %s\n", time.Since(now))
			// Emit compact JSON one line
			recordJson, err := json.Marshal(rec)
			if err != nil {
				log.Printf("marshal error: %v", err)
				continue
			}
			fmt.Println(string(recordJson))

			// --- Primary path: publish to EMQX ---
			// On success: blink twice (existing "all good" signal).
			// On failure: fall back to the Google Sheets path so data isn't
			// lost, then blink once (existing "problem" signal).
			err = PublishToEMQX(mqttClient, string(recordJson))

			if err != nil {
				log.Printf("EMQX publish error: %v — falling back to Google Sheets", err)

				sheetErr := SubmitToGoogleFormJSONOnly(ctx, string(recordJson))
				if sheetErr != nil {
					blinkOnce(time.Duration(time.Second * 1))
					log.Printf("Fallback form submit ALSO failed: %v", sheetErr)
				} else {
					blinkOnce()
					time.Sleep(300 * time.Millisecond)
					blinkOnce()
				}
			} else {
				// EMQX publish succeeded — same "all good" blink as before.
				blinkOnce()
				time.Sleep(300 * time.Millisecond)
				blinkOnce()
			}
		}
	}
}

/* ------------------- EMQX / MQTT ------------------- */

const (
	emqxDefaultConnectTimeout = 10 * time.Second
	emqxDefaultPublishTimeout = 10 * time.Second
	emqxQoS                   = byte(1) // at-least-once: good default for telemetry
)

// InitEMQXClient creates and connects an MQTT client to the broker in
// config.yaml. It returns immediately after the first connect attempt —
// paho's AutoReconnect/ConnectRetry handle drops and future retries in the
// background, so the caller doesn't need its own reconnect loop.
//
// If EMQXBrokerURL is empty, this returns (nil, error) and PublishToEMQX
// will fail every call (triggering the Sheets fallback) until config.yaml
// is fixed and the service restarted.
func InitEMQXClient() (mqtt.Client, error) {
	if CNF.EMQXBrokerURL == "" {
		return nil, fmt.Errorf("emqxBrokerURL not set in config.yaml")
	}

	clientID := "device-" + CNF.DeviceID
	if CNF.DeviceID == "" {
		log.Println("WARNING: deviceID is empty in config.yaml; topic will be 'device/'")
		clientID = "device-unknown"
	}

	opts := mqtt.NewClientOptions()
	opts.AddBroker(CNF.EMQXBrokerURL)
	opts.SetClientID(clientID)
	if CNF.EMQXUsername != "" {
		opts.SetUsername(CNF.EMQXUsername)
	}
	if CNF.EMQXPassword != "" {
		opts.SetPassword(CNF.EMQXPassword)
	}

	connectTimeout := emqxDefaultConnectTimeout
	if CNF.EMQXConnectTimeoutSecond > 0 {
		connectTimeout = time.Duration(CNF.EMQXConnectTimeoutSecond) * time.Second
	}
	opts.SetConnectTimeout(connectTimeout)

	// Keep it simple but resilient: auto-reconnect forever, modest backoff.
	opts.SetAutoReconnect(true)
	opts.SetMaxReconnectInterval(30 * time.Second)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(5 * time.Second)

	opts.SetOnConnectHandler(func(c mqtt.Client) {
		log.Println("EMQX: connected")
	})
	opts.SetConnectionLostHandler(func(c mqtt.Client, err error) {
		log.Printf("EMQX: connection lost: %v (auto-reconnect will retry)", err)
	})

	client := mqtt.NewClient(opts)

	// Kick off the initial connect. With ConnectRetry=true this call still
	// returns a token; we wait up to connectTimeout for the FIRST attempt
	// only, then return — subsequent retries happen in the background and
	// don't block startup.
	token := client.Connect()
	if !token.WaitTimeout(connectTimeout) {
		return client, fmt.Errorf("EMQX initial connect timed out after %s (will keep retrying in background)", connectTimeout)
	}
	if err := token.Error(); err != nil {
		return client, fmt.Errorf("EMQX initial connect error (will keep retrying in background): %w", err)
	}

	return client, nil
}

// PublishToEMQX sends jsonPayload to topic "device/<deviceID>" at QoS 1.
// Simple by design: one publish, one wait-with-timeout, one error return.
// The caller (main's ticker loop) decides what to do on failure — currently
// that's falling back to SubmitToGoogleFormJSONOnly.
func PublishToEMQX(client mqtt.Client, jsonPayload string) error {
	if client == nil {
		return fmt.Errorf("EMQX client not initialized")
	}
	if !client.IsConnected() {
		return fmt.Errorf("EMQX not connected")
	}

	topic := "device/" + CNF.DeviceID

	publishTimeout := emqxDefaultPublishTimeout
	if CNF.EMQXPublishTimeoutSecond > 0 {
		publishTimeout = time.Duration(CNF.EMQXPublishTimeoutSecond) * time.Second
	}

	token := client.Publish(topic, emqxQoS, false /* retained */, jsonPayload)
	if !token.WaitTimeout(publishTimeout) {
		return fmt.Errorf("EMQX publish to %q timed out after %s", topic, publishTimeout)
	}
	if err := token.Error(); err != nil {
		return fmt.Errorf("EMQX publish to %q failed: %w", topic, err)
	}
	return nil
}

/* ------------------- DHT ------------------- */

type HumidityTemperature struct {
	Humidity    float32
	Temperature float32
}

func GetTemperatureHumidityReader(ctx context.Context) (res func() (HumidityTemperature, error), initErr error) {
	log.Println("Init getDhtReader...")

	timeNow := time.Now()
	defer func() {
		log.Printf("Time passed to Init getDhtReader done: %v", time.Since(timeNow))
	}()

	// 1. Initialize the GPIO host
	err := dht.HostInit()
	if err != nil {
		return nil, err
	}

	// 2. Create a new DHT22 reader on GPIO 19
	// Options: dht.Celsius or dht.Fahrenheit
	sensor, err := dht.NewDHT(fmt.Sprintf("GPIO%d", CNF.DhtPinName), dht.Celsius, "dht22")
	if err != nil {
		return nil, err
	}

	var (
		temp, hu float32
		lastErr  error
		mu       sync.RWMutex
	)
	go func() {
		for {
			select {
			case <-ctx.Done():
				lastErr = ctx.Err()
				return
			default:

			}
			h, t, err := sensor.ReadRetry(3)
			if err != nil {
				mu.Lock()
				lastErr = err
				mu.Unlock()
				time.Sleep(time.Second * 3)
				continue
			}
			mu.Lock()
			lastErr = nil
			temp = float32(t)
			hu = float32(h)
			mu.Unlock()
			time.Sleep(time.Second * 3)

		}

	}()
	return func() (HumidityTemperature, error) {
		mu.Lock()
		defer mu.Unlock()
		return HumidityTemperature{Humidity: hu, Temperature: temp}, lastErr
	}, nil
}

/* ------------------- PMS7003 ------------------- */

type PMSATMData struct {
	// Standard Particulate Matter (CF=1, μg/m³)
	PM1_0_Std  uint16
	PM2_5_Std  uint16
	PM10_0_Std uint16

	// Atmospheric Environment (μg/m³)
	PM1_0_ATM  uint16
	PM2_5_ATM  uint16
	PM10_0_ATM uint16

	// Particle Counts (per 0.1 Litres of air)
	Count0_3um  uint16
	Count0_5um  uint16
	Count1_0um  uint16
	Count2_5um  uint16
	Count5_0um  uint16
	Count10_0um uint16
}

func GetPMS5003Reader(ctx context.Context) (
	func() (PMSATMData, error),
	error,
) {

	log.Println("INIT GetPMS5003Reader...")
	nowLog := time.Now()
	defer func() {
		log.Println("Done GetPMS5003Reader..., Timestamped:", time.Since(nowLog))
	}()
	mode := &serial.Mode{
		BaudRate: 9600,
		DataBits: 8,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
	}

	port, err := serial.Open(CNF.PMPinName, mode)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() {
		port.Close()
	})

	var (
		mu        sync.RWMutex
		latest    PMSATMData
		lastError error = fmt.Errorf("PMS: no frame yet")
	)

	// --- BACKGROUND READER ---
	go func() {
		defer log.Println("PMS5003 reader stopped")

		buf := make([]byte, 1)
		frame := make([]byte, 32)

		setErr := func(e error) { mu.Lock(); lastError = e; mu.Unlock() }

		for {
			if ctx.Err() != nil {
				setErr(ctx.Err())
				return
			}

			// find header 0x42
			if _, err := port.Read(buf); err != nil {
				setErr(err)
				continue
			}
			if buf[0] != 0x42 {
				continue
			}

			// second header byte 0x4D
			if _, err := port.Read(buf); err != nil {
				setErr(err)
				continue
			}
			if buf[0] != 0x4D {
				continue
			}

			// read remaining 30 bytes
			rest := make([]byte, 30)
			if _, err := io.ReadFull(port, rest); err != nil {
				setErr(err)
				continue
			}

			frame[0] = 0x42
			frame[1] = 0x4D
			copy(frame[2:], rest)

			// Checksum calculation (Sum of bytes 0 to 29)
			var sum uint32
			for i := 0; i < 30; i++ {
				sum += uint32(frame[i])
			}
			if uint16(sum&0xFFFF) != binary.BigEndian.Uint16(frame[30:32]) {
				continue // bad frame, keep scanning
			}

			mu.Lock()
			latest = PMSATMData{
				// Standard particulate matter
				PM1_0_Std:  binary.BigEndian.Uint16(frame[4:6]),
				PM2_5_Std:  binary.BigEndian.Uint16(frame[6:8]),
				PM10_0_Std: binary.BigEndian.Uint16(frame[8:10]),

				// Atmospheric environment
				PM1_0_ATM:  binary.BigEndian.Uint16(frame[10:12]),
				PM2_5_ATM:  binary.BigEndian.Uint16(frame[12:14]),
				PM10_0_ATM: binary.BigEndian.Uint16(frame[14:16]),

				// Particle counts
				Count0_3um:  binary.BigEndian.Uint16(frame[16:18]),
				Count0_5um:  binary.BigEndian.Uint16(frame[18:20]),
				Count1_0um:  binary.BigEndian.Uint16(frame[20:22]),
				Count2_5um:  binary.BigEndian.Uint16(frame[22:24]),
				Count5_0um:  binary.BigEndian.Uint16(frame[24:26]),
				Count10_0um: binary.BigEndian.Uint16(frame[26:28]),
			}
			lastError = nil
			fmt.Println("New success read from PMS")
			mu.Unlock()
		}
	}()

	// --- READER FUNCTION (non-blocking) ---
	reader := func() (PMSATMData, error) {
		mu.RLock()
		defer mu.RUnlock()

		return latest, lastError
	}

	return reader, nil
}

/* ------------------- GPS (NEO-6M) ------------------- */

type GPSFix struct {
	Latitude   float64
	Longitude  float64
	AltitudeM  float64
	Satellites int

	// From NMEA GGA:
	// "0" = no fix
	// "1" = GPS fix
	// "2" = DGPS fix
	// etc.
	FixQuality string

	HasFix bool

	// From NMEA RMC:
	SpeedKnots float64 // speed over ground in knots
	SpeedKPH   float64 // speed over ground in kilometers/hour
	TrackDeg   float64 // course/track over ground in degrees true
}

func GetGPSReaderActive(ctx context.Context) (
	func() (GPSFix, error),
	error,
) {
	log.Println("Init GetGPSReaderPassive (NMEA Mode)...")

	mode := &serial.Mode{BaudRate: 9600}

	port, err := serial.Open(CNF.GPSPortNameAlt, mode)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() {
		_ = port.Close()
	})

	// Equivalent to:
	// echo '$GPS_START' > /dev/ttyUSB2
	if _, err := port.Write([]byte("$GPS_START\n")); err != nil {
		_ = port.Close()
		return nil, fmt.Errorf("failed to initialize GPS with $GPS_START: %w", err)
	}

	var mu sync.RWMutex
	var lastFix GPSFix
	var lastErr error

	go func() {
		defer log.Println("GPS NMEA reader stopped")

		scanner := bufio.NewScanner(port)
		scanner.Buffer(make([]byte, 1024), 64*1024)

		for scanner.Scan() {
			if lastErr != nil {
				if strings.Contains(strings.ToLower(lastErr.Error()), "port has been closed") {
					break
				}
			}

			select {
			case <-ctx.Done():
				lastErr = ctx.Err()
				return
			default:
			}

			line := strings.TrimSpace(scanner.Text())
			if line == "" || !strings.HasPrefix(line, "$") {
				continue
			}

			sentence, err := nmea.Parse(line)
			if err != nil {
				mu.Lock()
				lastErr = err
				mu.Unlock()
				log.Println("NMEA parse error:", err, "line:", line)
				continue
			}

			mu.Lock()

			switch s := sentence.(type) {
			case nmea.GGA:
				lastFix.Latitude = s.Latitude
				lastFix.Longitude = s.Longitude
				lastFix.AltitudeM = s.Altitude
				lastFix.Satellites = int(s.NumSatellites)
				lastFix.FixQuality = s.FixQuality
				lastFix.HasFix = s.FixQuality != nmea.Invalid

			case nmea.RMC:
				lastFix.Latitude = s.Latitude
				lastFix.Longitude = s.Longitude
				lastFix.HasFix = s.Validity == "A"
				lastFix.SpeedKnots = s.Speed
				lastFix.SpeedKPH = s.Speed * 1.852
				lastFix.TrackDeg = s.Course

				if s.Validity == "A" && lastFix.FixQuality == "" {
					lastFix.FixQuality = "1"
				} else if s.Validity != "A" {
					lastFix.FixQuality = "0"
				}

			case nmea.VTG:
				lastFix.TrackDeg = s.TrueTrack
				lastFix.SpeedKnots = s.GroundSpeedKnots
				lastFix.SpeedKPH = s.GroundSpeedKPH
			}

			lastErr = nil
			mu.Unlock()
		}

		if err := scanner.Err(); err != nil {
			mu.Lock()
			lastErr = err
			mu.Unlock()

			log.Println("GPS scanner error:", err)
		}
	}()

	reader := func() (GPSFix, error) {
		mu.RLock()
		defer mu.RUnlock()
		return lastFix, lastErr
	}

	return reader, nil
}

/* ------------------- System & Network ------------------- */

type SystemSnapshot struct {
	LocalIP    string
	PublicIP   string
	CPUPct     float64
	CPUTempC   float64
	Load1      float64
	Load5      float64
	Load15     float64
	MemTotalMB int
	MemAvailMB int
	MemUsedMB  int
	UptimeSec  uint64
	Power      *PowerInfo
}

func GetSystemSnapshotReader() func(ctx context.Context) (SystemSnapshot, error) {
	// cache previous /proc/stat for CPU %
	log.Println("INIT GetSystemSnapshotReader...")
	var prevInit bool

	return func(ctx context.Context) (SystemSnapshot, error) {
		log.Println("Read GetSystemSnapshotReader...")
		timeNow := time.Now()
		defer func() {
			log.Printf("Time passed to GetSystemSnapshotReader done: %v", time.Since(timeNow))
		}()
		// Local IP (UDP dial trick to discover primary outbound IP)
		localIP := localIP()

		// Public IP (ipify) with short timeout
		publicIP := publicIPWithTimeout(time.Duration(CNF.PublicIPHTTPTimeoutSecond) * time.Second)

		// CPU %
		var cpuPct float64
		// take two samples about 200ms apart
		idle1, total1, err := readProcStatCPU()
		if err == nil {
			time.Sleep(200 * time.Millisecond)
			idle2, total2, err2 := readProcStatCPU()
			if err2 == nil {
				cpuPct = cpuUsagePct(idle1, total1, idle2, total2)
				prevInit = true
			}
		}
		if !prevInit && err == nil {
			prevInit = true
		}

		// CPU temperature (Pi)
		cpuTemp := readCPUTempC()

		// Load avg
		l1, l5, l15 := readLoadAvg()

		// Memory
		memTotal, memAvail := readMemInfo()
		memUsed := 0
		if memTotal > 0 && memAvail >= 0 {
			memUsed = memTotal - memAvail
		}

		// Uptime
		uptime := readUptimeSec()

		// Power (fast firmware queries)
		pwr := &PowerInfo{}
		if out, err := runVcgencmd(ctx, 250*time.Millisecond, "get_throttled"); err == nil {
			if rawHex, v, e := parseGetThrottled(out); e == nil {
				pwr.RawHex = rawHex
				pwr.UnderVoltNow = bit(v, 0)
				pwr.FreqCappedNow = bit(v, 1)
				pwr.ThrottledNow = bit(v, 2)
				pwr.SoftTempLimitNow = bit(v, 3)
				pwr.UnderVoltOccurred = bit(v, 16)
				pwr.FreqCappedOccurred = bit(v, 17)
				pwr.ThrottledOccurred = bit(v, 18)
				pwr.SoftTempLimitOccurred = bit(v, 19)
			}
		}

		// Core rail is common across models
		if out, err := runVcgencmd(ctx, 250*time.Millisecond, "measure_volts", "core"); err == nil {
			if v, e := parseMeasureVolts(out); e == nil {
				pwr.VoltCore = v
			}
		}

		// These may not exist on all boards; ignore errors quickly
		if out, err := runVcgencmd(ctx, 200*time.Millisecond, "measure_volts", "sdram_c"); err == nil {
			if v, e := parseMeasureVolts(out); e == nil {
				pwr.VoltSDRAMC = v
			}
		}
		if out, err := runVcgencmd(ctx, 200*time.Millisecond, "measure_volts", "sdram_i"); err == nil {
			if v, e := parseMeasureVolts(out); e == nil {
				pwr.VoltSDRAMI = v
			}
		}
		if out, err := runVcgencmd(ctx, 200*time.Millisecond, "measure_volts", "sdram_p"); err == nil {
			if v, e := parseMeasureVolts(out); e == nil {
				pwr.VoltSDRAMP = v
			}
		}
		return SystemSnapshot{
			LocalIP:    localIP,
			PublicIP:   publicIP,
			CPUPct:     cpuPct,
			CPUTempC:   cpuTemp,
			Load1:      l1,
			Load5:      l5,
			Load15:     l15,
			MemTotalMB: memTotal / 1024,
			MemAvailMB: memAvail / 1024,
			MemUsedMB:  memUsed / 1024,
			UptimeSec:  uptime,
			Power:      pwr,
		}, nil
	}
}

/* ---- helpers for SystemSnapshot ---- */

func localIP() string {
	// Preferred: UDP dial to determine primary outbound interface IP
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		if la, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			return la.IP.String()
		}
	}
	// Fallback: enumerate interfaces
	ifaces, _ := net.Interfaces()
	for _, ifi := range ifaces {
		if (ifi.Flags & net.FlagUp) == 0 {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				ip := ipNet.IP
				if ip == nil || ip.IsLoopback() {
					continue
				}
				ip = ip.To4()
				if ip == nil {
					continue
				}
				return ip.String()
			}
		}
	}
	return ""
}

func publicIPWithTimeout(t time.Duration) string {
	client := &http.Client{Timeout: t}
	resp, err := client.Get("https://api.ipify.org")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readProcStatCPU() (idle, total uint64, err error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, 0, err
	}
	// cpu  user nice system idle iowait irq softirq steal guest guest_nice
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return 0, 0, fmt.Errorf("bad /proc/stat cpu line")
	}
	var nums []uint64
	for _, s := range fields[1:] {
		v, e := strconv.ParseUint(s, 10, 64)
		if e != nil {
			break
		}
		nums = append(nums, v)
	}
	for _, v := range nums {
		total += v
	}
	if len(nums) > 3 {
		idle = nums[3] // idle
		if len(nums) > 4 {
			idle += nums[4] // iowait
		}
	}
	return idle, total, nil
}

func cpuUsagePct(idle1, total1, idle2, total2 uint64) float64 {
	idleTicks := float64(idle2 - idle1)
	totalTicks := float64(total2 - total1)
	if totalTicks <= 0 {
		return 0
	}
	return (1.0 - idleTicks/totalTicks) * 100.0
}

func readCPUTempC() float64 {
	b, err := os.ReadFile("/sys/class/thermal/thermal_zone0/temp")
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v / 1000.0 // millidegrees C -> C
}

func readLoadAvg() (float64, float64, float64) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, 0, 0
	}
	parts := strings.Fields(string(b))
	if len(parts) < 3 {
		return 0, 0, 0
	}
	f1, _ := strconv.ParseFloat(parts[0], 64)
	f5, _ := strconv.ParseFloat(parts[1], 64)
	f15, _ := strconv.ParseFloat(parts[2], 64)
	return f1, f5, f15
}

func readMemInfo() (totalKB int, availKB int) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "MemTotal:") {
			totalKB = parseKB(line)
		} else if strings.HasPrefix(line, "MemAvailable:") {
			availKB = parseKB(line)
		}
		if totalKB > 0 && availKB > 0 {
			break
		}
	}
	return totalKB, availKB
}

func parseKB(line string) int {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	v, _ := strconv.Atoi(fields[1]) // already in kB
	return v
}

func readUptimeSec() uint64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	f, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return uint64(f)
}

func round1(f float64) float64 {
	return mathRound(f*10) / 10
}

func mathRound(f float64) float64 {
	if f < 0 {
		return float64(int64(f - 0.5))
	}
	return float64(int64(f + 0.5))
}

// runVcgencmd runs `vcgencmd <args...>` with a short timeout and returns trimmed stdout.
func runVcgencmd(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "vcgencmd", args...)
	out, err := cmd.Output()
	if cctx.Err() == context.DeadlineExceeded {
		return "", cctx.Err()
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func parseGetThrottled(s string) (rawHex string, v uint64, _ error) {
	// expected form: "throttled=0x50005"
	rawHex = ""
	parts := strings.SplitN(s, "=", 2)
	if len(parts) != 2 {
		return "", 0, fmt.Errorf("unexpected get_throttled: %q", s)
	}
	raw := strings.TrimSpace(parts[1])
	rawHex = raw
	// allow "0x..." or plain hex
	raw = strings.TrimPrefix(raw, "0x")
	val, err := strconv.ParseUint(raw, 16, 64)
	return rawHex, val, err
}

func bit(v uint64, n uint) bool { return (v>>n)&1 == 1 }

func parseMeasureVolts(s string) (float64, error) {
	// e.g., "volt=0.8625V"
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "volt=")
	s = strings.TrimSuffix(s, "v")
	return strconv.ParseFloat(s, 64)
}

/* ------------------- JSON Log Types ------------------- */

type LogLine struct {
	TimeUnix int64  `json:"time_unix"`
	TS       string `json:"ts"`
	//DHT      *HumidityTemperature `json:"dht,omitempty"`
	PM     *PMSATMData     `json:"pm,omitempty"`
	GPS    *GPSFix         `json:"gps,omitempty"`
	Sys    *SystemSnapshot `json:"sys,omitempty"`
	Errors []string        `json:"errors,omitempty"`
	SCD    *SCDData        `json:"scd,omitempty"`
	SGP41  *SGP41Data      `json:"sgp41,omitempty"`
}

type DHTReading struct {
	HumidityPct float32 `json:"humidity_pct"`
	TempC       float32 `json:"temp_c"`
}

type SGP41Data struct {
	SRAWVOC uint16 `json:"sraw_voc"`
	SRAWNOx uint16 `json:"sraw_nox"`
}

type NetInfo struct {
	LocalIP  string `json:"local_ip"`
	PublicIP string `json:"public_ip"`
}

type SysInfo struct {
	CPUPct     float64 `json:"cpu_pct"`
	CPUTempC   float64 `json:"cpu_temp_c"`
	Load1      float64 `json:"load1"`
	Load5      float64 `json:"load5"`
	Load15     float64 `json:"load15"`
	MemTotalMB int     `json:"mem_total_mb"`
	MemAvailMB int     `json:"mem_avail_mb"`
	MemUsedMB  int     `json:"mem_used_mb"`
	UptimeSec  uint64  `json:"uptime_s"`
}

// add to JSON Log types section
type PowerInfo struct {
	// Raw flags from vcgencmd get_throttled
	RawHex string `json:"raw_hex"` // e.g., "0x0" or "0x50005"

	// "current" state (bits 0..3)
	UnderVoltNow     bool `json:"undervolt_now"`   // bit 0
	FreqCappedNow    bool `json:"freq_capped_now"` // bit 1
	ThrottledNow     bool `json:"throttled_now"`   // bit 2
	SoftTempLimitNow bool `json:"soft_temp_now"`   // bit 3

	// "occurred" since boot (bits 16..19)
	UnderVoltOccurred     bool `json:"undervolt_occurred"`   // bit 16
	FreqCappedOccurred    bool `json:"freq_capped_occurred"` // bit 17
	ThrottledOccurred     bool `json:"throttled_occurred"`   // bit 18
	SoftTempLimitOccurred bool `json:"soft_temp_occurred"`   // bit 19

	// Rails (best-effort; some models expose only core)
	VoltCore   float64 `json:"vcore_v,omitempty"`
	VoltSDRAMC float64 `json:"vsdram_c_v,omitempty"`
	VoltSDRAMI float64 `json:"vsdram_i_v,omitempty"`
	VoltSDRAMP float64 `json:"vsdram_p_v,omitempty"`
}

/* ------------------- SCD30 (CO2 + Temp + Humidity, I²C) ------------------- */

type SCDData struct {
	CO2ppm   float32
	TempC    float32
	Humidity float32
}

// SCD30 constants — from the Sensirion datasheet.
const (
	scd30Addr                      = 0x61
	scd30CmdStartContinuous        = 0x0010
	scd30CmdStopContinuous         = 0x0104
	scd30CmdSetMeasurementInterval = 0x4600
	scd30CmdGetDataReady           = 0x0202
	scd30CmdReadMeasurement        = 0x0300
	scd30CmdSetTemperatureOffset   = 0x5403
	scd30CmdReadFirmwareVersion    = 0xD100
)

// crc8 per the SCD30 datasheet (polynomial 0x31, init 0xFF).
// Every 2 data bytes returned by the sensor are followed by a CRC byte
// covering those 2 bytes.
func scd30CRC8(data []byte) byte {
	crc := byte(0xFF)
	for _, b := range data {
		crc ^= b
		for i := 0; i < 8; i++ {
			if crc&0x80 != 0 {
				crc = (crc << 1) ^ 0x31
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// Write a 2-byte command (no argument).
func scd30WriteCmd(dev *i2c.Dev, cmd uint16) error {
	buf := []byte{byte(cmd >> 8), byte(cmd & 0xFF)}
	return dev.Tx(buf, nil)
}

// Write a 2-byte command followed by a 2-byte argument + its CRC.
func scd30WriteCmdArg(dev *i2c.Dev, cmd, arg uint16) error {
	argHi := byte(arg >> 8)
	argLo := byte(arg & 0xFF)
	crc := scd30CRC8([]byte{argHi, argLo})
	buf := []byte{
		byte(cmd >> 8), byte(cmd & 0xFF),
		argHi, argLo, crc,
	}
	return dev.Tx(buf, nil)
}

// Send a command, wait, then read N bytes (must be a multiple of 3 —
// each 2 data bytes is followed by a CRC byte).
func scd30ReadResponse(dev *i2c.Dev, cmd uint16, n int, waitMs int) ([]byte, error) {
	if err := scd30WriteCmd(dev, cmd); err != nil {
		return nil, err
	}
	if waitMs > 0 {
		time.Sleep(time.Duration(waitMs) * time.Millisecond)
	}
	buf := make([]byte, n)
	if err := dev.Tx(nil, buf); err != nil {
		return nil, err
	}
	// Verify CRCs and strip them.
	if n%3 != 0 {
		return nil, fmt.Errorf("SCD30 read length %d not a multiple of 3", n)
	}
	out := make([]byte, 0, (n/3)*2)
	for i := 0; i < n; i += 3 {
		got := scd30CRC8(buf[i : i+2])
		if got != buf[i+2] {
			return nil, fmt.Errorf("SCD30 CRC mismatch at offset %d: got %02x want %02x",
				i, got, buf[i+2])
		}
		out = append(out, buf[i], buf[i+1])
	}
	return out, nil
}

// Convert 4 big-endian bytes into an IEEE-754 float32.
func scd30BytesToFloat(b []byte) float32 {
	bits := binary.BigEndian.Uint32(b)
	return math.Float32frombits(bits)
}

func GetSCD30Reader(ctx context.Context) (func() (SCDData, error), error) {
	log.Println("Init GetSCD30Reader...")
	tStart := time.Now()
	defer func() {
		log.Printf("Time to init SCD30: %v", time.Since(tStart))
	}()

	if !CNF.Scd30Enabled {
		return nil, fmt.Errorf("SCD30 disabled in config")
	}

	// Initialize periph host (safe to call multiple times).
	if _, err := host.Init(); err != nil {
		return nil, fmt.Errorf("periph host init: %w", err)
	}

	busName := CNF.Scd30I2CBus
	if busName == "" {
		busName = "/dev/i2c-1"
	}
	bus, err := i2creg.Open(busName)
	if err != nil {
		return nil, fmt.Errorf("open i2c bus %s: %w", busName, err)
	}
	context.AfterFunc(ctx, func() { _ = bus.Close() })

	dev := &i2c.Dev{Bus: bus, Addr: scd30Addr}

	// Firmware version — read-back sanity that we can talk to the sensor.
	if fw, err := scd30ReadResponse(dev, scd30CmdReadFirmwareVersion, 3, 3); err == nil {
		log.Printf("SCD30 firmware: major=%d minor=%d", fw[0], fw[1])
	} else {
		return nil, fmt.Errorf("SCD30 firmware read failed (wrong wiring or address?): %w", err)
	}

	// Optional temperature offset — sensor self-heats and reads high; user
	// can compensate via config. Value is in units of 0.01 °C.
	if CNF.Scd30TemperatureOffsetC > 0 {
		offset := uint16(CNF.Scd30TemperatureOffsetC * 100.0)
		if err := scd30WriteCmdArg(dev, scd30CmdSetTemperatureOffset, offset); err != nil {
			log.Printf("SCD30 set temp offset failed (non-fatal): %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Set measurement interval (2..1800 s). Clamp to safe range.
	interval := CNF.Scd30MeasureIntervalSec
	if interval < 2 {
		interval = 5
	}
	if interval > 1800 {
		interval = 1800
	}
	if err := scd30WriteCmdArg(dev, scd30CmdSetMeasurementInterval, uint16(interval)); err != nil {
		return nil, fmt.Errorf("SCD30 set interval: %w", err)
	}
	time.Sleep(20 * time.Millisecond)

	// Start continuous measurement. Argument = ambient pressure in mbar
	// (700..1400), or 0 to disable pressure compensation.
	if err := scd30WriteCmdArg(dev, scd30CmdStartContinuous, CNF.Scd30AmbientPressureMbar); err != nil {
		return nil, fmt.Errorf("SCD30 start continuous: %w", err)
	}

	var (
		mu        sync.RWMutex
		latest    SCDData
		lastError error = fmt.Errorf("SCD30: no measurement yet")
	)

	setErr := func(e error) { mu.Lock(); lastError = e; mu.Unlock() }

	go func() {
		defer log.Println("SCD30 reader stopped")

		// Poll the data-ready flag; when it flips to 1, read the measurement.
		// We poll at ~1 s (sensor internal cycle is 2..N s from config).
		pollEvery := 1 * time.Second

		for {
			select {
			case <-ctx.Done():
				setErr(ctx.Err())
				// best-effort stop the sensor on shutdown so it isn't left
				// burning power in continuous mode until next boot.
				_ = scd30WriteCmd(dev, scd30CmdStopContinuous)
				return
			default:
			}

			resp, err := scd30ReadResponse(dev, scd30CmdGetDataReady, 3, 3)
			if err != nil {
				setErr(fmt.Errorf("SCD30 data-ready: %w", err))
				time.Sleep(pollEvery)
				continue
			}
			ready := binary.BigEndian.Uint16(resp) == 1
			if !ready {
				time.Sleep(pollEvery)
				continue
			}

			// Fresh measurement waiting — 18 bytes: 6 words (3 data + 3 CRC each)
			//   [0..3]  CO2 ppm (float32)
			//   [4..7]  Temperature C (float32)
			//   [8..11] Humidity %RH (float32)
			m, err := scd30ReadResponse(dev, scd30CmdReadMeasurement, 18, 4)
			if err != nil {
				setErr(fmt.Errorf("SCD30 read measurement: %w", err))
				time.Sleep(pollEvery)
				continue
			}

			co2 := scd30BytesToFloat(m[0:4])
			tC := scd30BytesToFloat(m[4:8])
			rH := scd30BytesToFloat(m[8:12])

			mu.Lock()
			latest = SCDData{CO2ppm: co2, TempC: tC, Humidity: rH}
			lastError = nil
			mu.Unlock()

			time.Sleep(pollEvery)
		}
	}()

	reader := func() (SCDData, error) {
		mu.RLock()
		defer mu.RUnlock()
		return latest, lastError
	}
	return reader, nil
}

/* ------------------- SGP41 (VOC + NOx, I2C) ------------------- */

const (
	sgp41Addr            = 0x59
	sgp41CmdSerial       = 0x3682
	sgp41CmdConditioning = 0x2612
	sgp41CmdMeasureRaw   = 0x2619
)

func sgp41CRC8(data []byte) byte {
	crc := byte(0xFF)

	for _, b := range data {
		crc ^= b

		for i := 0; i < 8; i++ {
			if crc&0x80 != 0 {
				crc = (crc << 1) ^ 0x31
			} else {
				crc <<= 1
			}
		}
	}

	return crc
}

func sgp41WriteCommand(dev *i2c.Dev, cmd uint16, args []byte) error {

	buf := []byte{
		byte(cmd >> 8),
		byte(cmd & 0xff),
	}

	buf = append(buf, args...)

	return dev.Tx(buf, nil)
}

func sgp41ReadWords(dev *i2c.Dev, count int) ([]uint16, error) {

	raw := make([]byte, count*3)

	if err := dev.Tx(nil, raw); err != nil {
		return nil, err
	}

	out := make([]uint16, count)

	for i := 0; i < count; i++ {

		data := raw[i*3 : i*3+2]
		crc := raw[i*3+2]

		if sgp41CRC8(data) != crc {
			return nil, fmt.Errorf("SGP41 CRC error")
		}

		out[i] = binary.BigEndian.Uint16(data)
	}

	return out, nil
}

func sgp41HumidityTemperatureArgs(temp float64, humidity float64) []byte {

	rhTicks := uint16(humidity * 65535 / 100)

	tempTicks := uint16(
		(temp + 45) * 65535 / 175,
	)

	return []byte{
		byte(rhTicks >> 8),
		byte(rhTicks),
		sgp41CRC8([]byte{
			byte(rhTicks >> 8),
			byte(rhTicks),
		}),

		byte(tempTicks >> 8),
		byte(tempTicks),
		sgp41CRC8([]byte{
			byte(tempTicks >> 8),
			byte(tempTicks),
		}),
	}
}

var temp = 25.0
var hum = 50.0

func GetSGP41Reader(ctx context.Context) (
	func() (SGP41Data, error),
	error,
) {

	log.Println("Init SGP41")

	if !CNF.Sgp41Enabled {
		return nil, fmt.Errorf("SGP41 disabled")
	}

	if _, err := host.Init(); err != nil {
		return nil, err
	}

	busName := CNF.Sgp41I2CBus

	if busName == "" {
		busName = "/dev/i2c-1"
	}

	bus, err := i2creg.Open(busName)

	if err != nil {
		return nil, err
	}

	context.AfterFunc(ctx, func() {
		bus.Close()
	})

	dev := &i2c.Dev{
		Bus:  bus,
		Addr: sgp41Addr,
	}

	// conditioning phase

	seconds := CNF.Sgp41ConditioningSecond

	if seconds <= 0 {
		seconds = 10
	}

	log.Printf("SGP41 conditioning %d seconds", seconds)

	for i := 0; i < seconds; i++ {

		if err := sgp41WriteCommand(
			dev,
			sgp41CmdConditioning,
			sgp41HumidityTemperatureArgs(temp, hum),
		); err != nil {
			return nil, err
		}

		time.Sleep(time.Second)

		_, err := sgp41ReadWords(dev, 1)

		if err != nil {
			return nil, err
		}
	}

	var (
		mu      sync.RWMutex
		last    SGP41Data
		lastErr error = fmt.Errorf("SGP41 no data")
	)

	go func() {

		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {

			select {

			case <-ctx.Done():
				return

			case <-ticker.C:

				err := sgp41WriteCommand(
					dev,
					sgp41CmdMeasureRaw,
					sgp41HumidityTemperatureArgs(temp, hum),
				)

				if err != nil {
					mu.Lock()
					lastErr = err
					mu.Unlock()
					continue
				}

				time.Sleep(50 * time.Millisecond)

				values, err := sgp41ReadWords(dev, 2)

				if err != nil {
					mu.Lock()
					lastErr = err
					mu.Unlock()
					continue
				}

				mu.Lock()

				last = SGP41Data{
					SRAWVOC: values[0],
					SRAWNOx: values[1],
				}

				lastErr = nil

				mu.Unlock()

			}
		}

	}()

	return func() (SGP41Data, error) {

		mu.RLock()
		defer mu.RUnlock()

		return last, lastErr
	}, nil
}

func SubmitToGoogleFormJSONOnly(ctx context.Context, jsonStr string) error {
	if CNF.GoogleFormID == "" || CNF.PayloadEntry == "" {
		return nil // nothing to do
	}
	formURL := "https://docs.google.com/forms/d/e/" + CNF.GoogleFormID + "/formResponse"

	vals := url.Values{}
	vals.Set(CNF.PayloadEntry, jsonStr)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, formURL, strings.NewReader(vals.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var googleHTTPClient = &http.Client{
		Timeout: 35 * time.Second,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DisableKeepAlives:     true,
			MaxIdleConns:          0,
			IdleConnTimeout:       5 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
	resp, err := googleHTTPClient.Do(req)
	if err != nil {
		googleHTTPClient.CloseIdleConnections()
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		body, _ := io.ReadAll(&io.LimitedReader{R: resp.Body, N: 512})
		return fmt.Errorf("form submit status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// --- GPIO LED helpers ---

var ledLine *gpiocdev.Line

func initLED() {
	chip, err := gpiocdev.NewChip("gpiochip0")
	// todo check if we should close chip
	if err != nil {
		log.Fatalf("failed to open gpiochip: %v", err)
	}

	line, err := chip.RequestLine(CNF.LedPinName, gpiocdev.AsOutput(0)) // GPIO17 (pin 11)
	if err != nil {
		log.Fatalf("failed to request GPIO17: %v", err)
	}

	ledLine = line
	log.Println("GPIO LED initialized on GPIO17")
}

func blinkOnce(onDuration ...time.Duration) {
	if ledLine == nil {
		return
	}

	if len(onDuration) == 0 {
		onDuration = []time.Duration{1000 * time.Millisecond}
	}

	log.Println("Blinking GPIO LED")

	err := ledLine.SetValue(1)
	if err != nil {
		log.Println("failed to set LED value:", err)
		return
	}
	time.Sleep(onDuration[0])
	err = ledLine.SetValue(0)
	if err != nil {
		log.Println("failed to set LED value:", err)
		return
	}
}
