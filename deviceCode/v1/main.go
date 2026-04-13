package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/binary"
	"net/url"
	"regexp"

	"encoding/json"
	"fmt"

	"github.com/warthog618/go-gpiocdev"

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

	"github.com/MichaelS11/go-dht"
	nmea "github.com/adrianmo/go-nmea"
	serial "go.bug.st/serial"
	"gopkg.in/yaml.v3"
)

/* ---------- Configs (added public IP timeout) ---------- */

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
}

/* ---------- main: now gathers SYS + NET too ---------- */

var GPSReaderConst func(ctx context.Context) (GPSFix, error)

func getGPSReader(ctx context.Context) func(ctx context.Context) (GPSFix, error) {
	if GPSReaderConst != nil {
		return GPSReaderConst
	}
	gps, _, err := GetGPSReaderPassive(ctx)
	if err != nil {
		GPSReaderConst = nil
		log.Printf("error initializing GPS: %v", err)
		return func(ctx context.Context) (GPSFix, error) {
			return GPSFix{}, err
		}
	}
	GPSReaderConst = gps
	return GPSReaderConst
}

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

	pmReader, closePM, err := GetPMS5003Reader(ctx)
	if err != nil {
		log.Printf("error initializing PMS7003: %v", err)
	}
	defer closePM()

	sysReader := GetSystemSnapshotReader()

	getTemperatureHumidityReader, _ := GetTemperatureHumidityReader(ctx)

	period := 5 * time.Second
	if CNF.SendRateSecond > 0 {
		period = time.Duration(CNF.SendRateSecond) * time.Second
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()

	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			log.Println("shutting down...")
			return
		case <-ticker.C:
			// Read sensors concurrently, then print one JSON line.
			var (
				dhtVal HumidityTemperature
				pmVal  PMSATMData
				gpsVal GPSFix
				sysVal SystemSnapshot

				dhtErr, pmErr, gpsErr, sysErr error
			)

			wg.Add(4)
			fmt.Println("Time start requesting sensors: ", time.Now())
			go func() {
				defer wg.Done()

				dhtVal, dhtErr = getTemperatureHumidityReader(ctx)

			}()

			go func() {
				defer wg.Done()
				if pmReader != nil {
					pmVal, pmErr = pmReader(ctx)
				}
			}()

			go func() {
				defer wg.Done()

				gpsVal, gpsErr = getGPSReader(ctx)(ctx)

			}()

			go func() {
				defer wg.Done()
				sysVal, sysErr = sysReader(ctx)
			}()

			wg.Wait()

			now := time.Now().UTC().Format(time.RFC3339)
			fmt.Println("Time all sensors responded: ", now)

			rec := LogLine{
				TS: now,
			}

			if dhtErr == nil {
				rec.DHT = &DHTReading{
					HumidityPct: dhtVal.Humidity,
					TempC:       dhtVal.Temperature,
				}
			} else {
				rec.Errors = append(rec.Errors, fmt.Sprintf("dht:%v", dhtErr))
			}

			if pmErr == nil {
				rec.PM = &pmVal
			} else {
				rec.Errors = append(rec.Errors, fmt.Sprintf("PMS7003 Error:%v", pmErr))
			}

			if gpsErr == nil {
				if gpsVal.HasFix {
					rec.GPS = &GPSReading{
						Lat:        gpsVal.Latitude,
						Lon:        gpsVal.Longitude,
						AltM:       gpsVal.AltitudeM,
						Satellites: gpsVal.Satellites,
						FixQuality: gpsVal.FixQuality,
						HasFix:     gpsVal.HasFix,
					}
				} else {
					rec.GPS = &GPSReading{HasFix: false, FixQuality: gpsVal.FixQuality, Satellites: gpsVal.Satellites}
				}
			} else {
				rec.Errors = append(rec.Errors, fmt.Sprintf("gps:%v", gpsErr))
			}

			if sysErr == nil {
				rec.Net = &NetInfo{
					LocalIP:  sysVal.LocalIP,
					PublicIP: sysVal.PublicIP,
				}
				rec.Sys = &SysInfo{
					CPUPct:     round1(sysVal.CPUPct),
					CPUTempC:   sysVal.CPUTempC,
					Load1:      sysVal.Load1,
					Load5:      sysVal.Load5,
					Load15:     sysVal.Load15,
					MemTotalMB: sysVal.MemTotalMB,
					MemAvailMB: sysVal.MemAvailMB,
					MemUsedMB:  sysVal.MemUsedMB,
					UptimeSec:  sysVal.UptimeSec,
				}
				if sysVal.Power != nil {
					rec.Power = sysVal.Power
				}
			} else {
				rec.Errors = append(rec.Errors, fmt.Sprintf("sys:%v", sysErr))
			}

			// Emit compact JSON one line
			recordJson, err := json.Marshal(rec)
			if err != nil {
				log.Printf("marshal error: %v", err)
				continue
			}
			fmt.Println(string(recordJson))
			// Append to Google Sheet (short timeout so we don't stall the 5s loop)

			ctxPost, cancel := context.WithTimeout(ctx, 2*time.Second)
			err = SubmitToGoogleFormJSONOnly(ctxPost, string(recordJson))
			cancel()
			if err != nil {
				blinkOnce(time.Duration(time.Second * 1))
				log.Printf("form submit error: %v", err)
			} else {

				// only blink if the POST worked

				blinkOnce()
				time.Sleep(300 * time.Millisecond)
				blinkOnce()

			}
		}
	}
}

/* ------------------- DHT ------------------- */

type HumidityTemperature struct {
	Humidity    float32
	Temperature float32
}

func GetTemperatureHumidityReader(ctx context.Context) (res func(ctx context.Context) (HumidityTemperature, error), initErr error) {
	log.Println("Init getDhtReader...")

	timeNow := time.Now()
	defer func() {
		log.Printf("Time passed to Init getDhtReader done: %v", time.Since(timeNow))
	}()

	// 1. Initialize the GPIO host
	err := dht.HostInit()
	if err != nil {
		return func(ctx context.Context) (HumidityTemperature, error) {
			return HumidityTemperature{}, err
		}, err
	}

	// 2. Create a new DHT22 reader on GPIO 19
	// Options: dht.Celsius or dht.Fahrenheit
	sensor, err := dht.NewDHT(fmt.Sprintf("GPIO%d", CNF.DhtPinName), dht.Celsius, "dht22")
	if err != nil {
		return func(ctx context.Context) (HumidityTemperature, error) {
			return HumidityTemperature{}, err
		}, err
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
	return func(ctx context.Context) (HumidityTemperature, error) {
		log.Println("Read getDhtReader...")
		timeNow = time.Now()
		defer func() {
			log.Printf("Time passed to Read getDhtReader done: %v", time.Since(timeNow))
		}()
		select {
		case <-ctx.Done():
			return HumidityTemperature{}, ctx.Err()
		default:
		}
		mu.Lock()
		defer mu.Unlock()
		return HumidityTemperature{Humidity: hu, Temperature: temp}, lastErr
	}, nil
}

/* ------------------- PMS7003 ------------------- */

//type PMS7003Reading struct {
//	PM1_0 int // PM1.0 (ambient)
//	PM2_5 int // PM2.5 (ambient)
//	PM10  int // PM10  (ambient)
//}

type PMSATMData struct {
	PM1_0_ATM  uint16
	PM2_5_ATM  uint16
	PM10_0_ATM uint16
}

func GetPMS5003Reader(ctx context.Context) (
	func(ctx context.Context) (PMSATMData, error),
	func(),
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
		return nil, func() {}, err
	}

	var (
		mu        sync.RWMutex
		latest    PMSATMData
		lastError error
		running   = true
	)
	closer := func() {
		running = false
		_ = port.Close()
	}

	// --- BACKGROUND READER ---
	go func() {
		defer log.Println("PMS5003 reader stopped")

		buf := make([]byte, 1)
		frame := make([]byte, 32)

		for running {
			if ctx.Err() != nil {
				lastError = ctx.Err()
				closer()
				continue
			}
			// find header 0x42
			if _, err := port.Read(buf); err != nil {
				lastError = err
				continue
			}
			if buf[0] != 0x42 {
				continue
			}

			// check second byte 0x4D
			if _, err := port.Read(buf); err != nil {
				lastError = err
				continue
			}
			if buf[0] != 0x4D {
				continue
			}

			// read remaining 30 bytes
			rest := make([]byte, 30)
			if _, err := io.ReadFull(port, rest); err != nil {
				lastError = err
				continue
			}

			frame[0] = 0x42
			frame[1] = 0x4D
			copy(frame[2:], rest)

			// checksum validation
			var sum uint32
			for i := 0; i < 30; i++ {
				sum += uint32(frame[i])
			}
			cs := binary.BigEndian.Uint16(frame[30:32])
			if uint16(sum&0xFFFF) != cs {
				continue // bad frame
			}

			// extract atmospheric values (correct ones)
			pm1 := binary.BigEndian.Uint16(frame[10:12])
			pm25 := binary.BigEndian.Uint16(frame[12:14])
			pm10 := binary.BigEndian.Uint16(frame[14:16])

			mu.Lock()
			latest = PMSATMData{
				PM1_0_ATM:  pm1,
				PM2_5_ATM:  pm25,
				PM10_0_ATM: pm10,
			}
			lastError = nil
			mu.Unlock()
		}
	}()

	// --- READER FUNCTION (non-blocking) ---
	reader := func(ctx context.Context) (PMSATMData, error) {
		timeNow := time.Now()
		defer func() {
			log.Printf("Time passed to Read PMS  done: %v", time.Since(timeNow))
		}()
		mu.RLock()
		defer mu.RUnlock()

		if lastError != nil {
			return PMSATMData{}, lastError
		}

		return latest, nil
	}

	// --- CLEANUP ---

	return reader, closer, nil
}

/* ------------------- GPS (NEO-6M) ------------------- */

type GPSFix struct {
	Latitude   float64
	Longitude  float64
	AltitudeM  float64
	Satellites int
	FixQuality string // "0" no fix, "1" GPS fix, "2" DGPS, etc. (NMEA GGA)
	HasFix     bool
}

func GetGPSReader(ctx context.Context) (
	func(ctx context.Context) (GPSFix, error),
	func(),
	error,
) {
	log.Println("Init GetGPSReader...")

	mode := &serial.Mode{BaudRate: 9600}

	port, err := serial.Open(CNF.GPSPortName, mode)
	if err != nil {
		port, err = serial.Open(CNF.GPSPortNameAlt, mode)
		if err != nil {
			return nil, func() {}, err
		}
	}
	err = port.SetReadTimeout(time.Second)
	if err != nil {
		return nil, nil, err
	}

	var mu sync.RWMutex
	var lastFix GPSFix
	var lastErr error

	// Background reader goroutine
	go func() {
		defer log.Println("GPS reader stopped")

		backoff := time.Second * 2

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			br := bufio.NewReader(port)

			line, err := br.ReadString('\n')
			if err != nil {
				log.Printf("GPS read error: %v", err)

				mu.Lock()
				lastErr = err
				mu.Unlock()

				// 🔴 Pause before retry
				time.Sleep(backoff)
				continue
			}

			msg, err := nmea.Parse(line)
			if err != nil {
				continue
			}

			var fix GPSFix

			switch v := msg.(type) {
			case nmea.RMC:
				if v.Validity == "A" {
					fix.Latitude = v.Latitude
					fix.Longitude = v.Longitude
					fix.HasFix = true
				}

			case nmea.GGA:
				fix.Latitude = v.Latitude
				fix.Longitude = v.Longitude
				fix.FixQuality = v.FixQuality
				fix.Satellites = int(v.NumSatellites)
				fix.AltitudeM = v.Altitude
				if v.FixQuality != "0" {
					fix.HasFix = true
				}
			}

			if fix.HasFix {
				mu.Lock()
				lastFix = fix
				lastErr = nil
				mu.Unlock()
			}
		}
	}()

	reader := func(ctx context.Context) (GPSFix, error) {
		mu.RLock()
		defer mu.RUnlock()

		if lastErr != nil {
			return GPSFix{}, lastErr
		}

		return lastFix, nil
	}

	closer := func() {
		_ = port.Close()
	}

	return reader, closer, nil
}

func GetGPSReaderPassive(ctx context.Context) (
	func(ctx context.Context) (GPSFix, error),
	func(),
	error,
) {
	log.Println("Init GetGPSReader (AT Command Mode)...")

	mode := &serial.Mode{BaudRate: 9600}
	port, err := serial.Open(CNF.GPSPortNameAlt, mode)
	if err != nil {
		return nil, nil, err
	}

	var mu sync.RWMutex
	var lastFix GPSFix
	var lastErr error

	// Helper to send command and get response
	queryModem := func(cmd string) (string, error) {
		_, err := port.Write([]byte(cmd + "\r\n"))
		if err != nil {
			return "", err
		}

		var response string
		scanner := bufio.NewScanner(port)
		for scanner.Scan() {
			line := scanner.Text()
			response += line + "\n"
			if strings.Contains(line, "OK") || strings.Contains(line, "ERROR") {
				break
			}
		}
		return response, scanner.Err()
	}

	// Background Polling Goroutine
	go func() {
		defer log.Println("GPS reader stopped")

		// 1. Initial Unlock
		queryModem("AT!ENTERCND=\"A710\"")

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			var fix GPSFix

			// 2. Get Location
			locResp, err := queryModem("AT!GPSLOC?")
			if err == nil && strings.Contains(locResp, "Lat:") {
				// Parse DMS: Lat: 43 Deg 42 Min 21.50 Sec N
				// You can use regex here or manual split
				fix.Latitude = parseDMS(locResp, "Lat")
				fix.Longitude = parseDMS(locResp, "Lon")
				fix.HasFix = true
			}

			// 3. Get Satellite Stats (Antenna Strength)
			satResp, _ := queryModem("AT!GPSSATINFO?")
			// Simple count of occurrences of "SV:"
			fix.Satellites = strings.Count(satResp, "SV:")

			mu.Lock()
			lastFix = fix
			lastErr = nil
			mu.Unlock()

			// 4. Poll interval (e.g., 5 seconds)
			time.Sleep(3 * time.Second)
		}
	}()

	reader := func(ctx context.Context) (GPSFix, error) {
		mu.RLock()
		defer mu.RUnlock()
		return lastFix, lastErr
	}

	closer := func() { _ = port.Close() }

	return reader, closer, nil
}

// Simple parser for the DMS format returned by MC7700
func parseDMS(resp, prefix string) float64 {
	re := regexp.MustCompile(prefix + `: (\d+) Deg (\d+) Min ([\d.]+) Sec ([NSEW])`)
	match := re.FindStringSubmatch(resp)
	if len(match) < 5 {
		return 0
	}

	deg, _ := strconv.ParseFloat(match[1], 64)
	min, _ := strconv.ParseFloat(match[2], 64)
	sec, _ := strconv.ParseFloat(match[3], 64)
	dir := match[4]

	dd := deg + (min / 60) + (sec / 3600)
	if dir == "S" || dir == "W" {
		dd = dd * -1
	}
	return dd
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
	TS     string      `json:"ts"`
	DHT    *DHTReading `json:"dht,omitempty"`
	PM     *PMSATMData `json:"pm,omitempty"`
	GPS    *GPSReading `json:"gps,omitempty"`
	Net    *NetInfo    `json:"net,omitempty"`
	Sys    *SysInfo    `json:"sys,omitempty"`
	Power  *PowerInfo  `json:"power,omitempty"` // <— NEW
	Errors []string    `json:"errors,omitempty"`
}

type DHTReading struct {
	HumidityPct float32 `json:"humidity_pct"`
	TempC       float32 `json:"temp_c"`
}

//type PMReading struct {
//	PM1_0ugm3 int `json:"pm1.0_ugm3"`
//	PM2_5ugm3 int `json:"pm2.5_ugm3"`
//	PM10ugm3  int `json:"pm10_ugm3"`
//}

type GPSReading struct {
	Lat        float64 `json:"lat"`
	Lon        float64 `json:"lon"`
	AltM       float64 `json:"alt_m"`
	Satellites int     `json:"sats"`
	FixQuality string  `json:"fix_quality"`
	HasFix     bool    `json:"has_fix"`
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

func SubmitToGoogleFormJSONOnly(ctx context.Context, jsonStr string) error {
	if CNF.GoogleFormID == "" || CNF.PayloadEntry == "" {
		return nil // nothing to do
	}
	formURL := "https://docs.google.com/forms/d/e/" + CNF.GoogleFormID + "/formResponse"

	vals := url.Values{}
	//https://docs.google.com/forms/d/e//viewform?usp=sharing&ouid=103953093915104912468
	vals.Set(CNF.PayloadEntry, jsonStr)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, formURL, strings.NewReader(vals.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		body, _ := io.ReadAll(&io.LimitedReader{R: resp.Body, N: 512})
		return fmt.Errorf("form submit status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// --- GPIO LED helpers (NEW) ---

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
