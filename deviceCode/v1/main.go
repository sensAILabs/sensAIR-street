package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/binary"
	"net/url"

	"encoding/json"
	"fmt"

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

	dht "github.com/MichaelS11/go-dht"
	nmea "github.com/adrianmo/go-nmea"
	serial "go.bug.st/serial"
	"gopkg.in/yaml.v3"
)

/* ---------- Configs (added public IP timeout) ---------- */

var CNF fileConfig

// Use an exported mirror for YAML decoding.
type fileConfig struct {
	DhtPinName                string `yaml:"dhtPinName"`
	DhtRetry                  int    `yaml:"dhtRetry"`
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

var dhtReaderConst func(ctx context.Context) (HumidityTemperature, error)

func getDhtReader() func(ctx context.Context) (HumidityTemperature, error) {

	if dhtReaderConst != nil {
		return dhtReaderConst
	}
	dhtReader2, err := GetTemperatureHumidityReader()
	if err != nil {
		dhtReaderConst = nil
		log.Printf("error initializing DHT: %v", err)

		return func(ctx context.Context) (HumidityTemperature, error) {
			return HumidityTemperature{}, err
		}
	}
	dhtReaderConst = dhtReader2
	return dhtReaderConst
}

var GPSReaderConst func(ctx context.Context) (GPSFix, error)

func getGPSReader() func(ctx context.Context) (GPSFix, error) {
	if GPSReaderConst != nil {
		return GPSReaderConst
	}
	gps, _, err := GetGPSReader()
	if err != nil {
		dhtReaderConst = nil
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
	actLED, pwrLED := ledPaths()

	// if you want the red LED when possible, try it first and fall back to ACT
	statusLight := pwrLED
	if statusLight == "" {
		statusLight = actLED
	}
	blinkOnce(statusLight)

	// Init SDS011 (GetPMS7003Reader)
	pmReader, closePM, err := GetPMS7003Reader()
	if err != nil {
		log.Printf("error initializing PMS7003: %v", err)
	}
	defer closePM()

	// Init GPS (NEO-6M on /dev/ttyACM0)

	//defer closeGPS()

	// Init System/Net snapshot reader
	sysReader := GetSystemSnapshotReader()

	// Ctrl-C / SIGTERM -> cancel context, stop ticker, clean exit
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
				pmVal  PMS7003Data
				gpsVal GPSFix
				sysVal SystemSnapshot

				dhtErr, pmErr, gpsErr, sysErr error
			)

			wg.Add(4)

			go func() {
				defer wg.Done()

				dhtVal, dhtErr = getDhtReader()(ctx)

			}()

			go func() {
				defer wg.Done()
				if pmReader != nil {
					pmVal, pmErr = pmReader(ctx)
				}
			}()

			go func() {
				defer wg.Done()

				gpsVal, gpsErr = getGPSReader()(ctx)

			}()

			go func() {
				defer wg.Done()
				sysVal, sysErr = sysReader(ctx)
			}()

			wg.Wait()

			now := time.Now().UTC().Format(time.RFC3339)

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
				blinkOnce(statusLight, time.Duration(time.Second*1))
				log.Printf("form submit error: %v", err)
			} else {

				// only blink if the POST worked

				blinkOnce(statusLight)
				time.Sleep(300 * time.Millisecond)
				blinkOnce(statusLight)

			}
		}
	}
}

/* ------------------- DHT ------------------- */

type HumidityTemperature struct {
	Humidity    float64
	Temperature float64
}

func GetTemperatureHumidityReader() (func(ctx context.Context) (HumidityTemperature, error), error) {
	log.Println("Init getDhtReader...")
	if err := dht.HostInit(); err != nil {
		return nil, err
	}
	sensor, err := dht.NewDHT(CNF.DhtPinName, dht.Celsius, CNF.DhtSensorType)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (HumidityTemperature, error) {
		log.Println("Read getDhtReader...")
		defer log.Println("Read getDhtReader Done...")
		select {
		case <-ctx.Done():
			return HumidityTemperature{}, ctx.Err()
		default:
		}
		h, t, err := sensor.ReadRetry(CNF.DhtRetry)
		if err != nil {
			return HumidityTemperature{}, err
		}
		return HumidityTemperature{Humidity: h, Temperature: t}, nil
	}, nil
}

/* ------------------- PMS7003 ------------------- */

//type PMS7003Reading struct {
//	PM1_0 int // PM1.0 (ambient)
//	PM2_5 int // PM2.5 (ambient)
//	PM10  int // PM10  (ambient)
//}

type PMS7003Data struct {
	// Concentration based on standard particle
	PM1_0_CF1  uint16
	PM2_5_CF1  uint16
	PM10_0_CF1 uint16

	// Concentration under atmospheric environment
	PM1_0_ATM  uint16
	PM2_5_ATM  uint16
	PM10_0_ATM uint16

	// Number of particles per 0.1L of air
	Count_0_3um  uint16
	Count_0_5um  uint16
	Count_1_0um  uint16
	Count_2_5um  uint16
	Count_5_0um  uint16
	Count_10_0um uint16
}

// GetPMS7003Reader Binary protocol per Plantower datasheet:
//
//	Header: 0x42 0x4D
//	Length: 2 bytes (big-endian) -> typically 28
//	Payload: 28 bytes containing CF=1 and ambient values
//	Checksum: 2 bytes (big-endian); sum of all bytes from header to end-2
//
// We read frames until one validates, then return ambient PM values.
func GetPMS7003Reader() (
	func(ctx context.Context) (PMS7003Data, error),
	func(),
	error,
) {
	log.Println("INIT GetPMS7003Reader... ", CNF.PMPinName)

	////mode := &serial.Mode{BaudRate: 9600}
	//mode := &serial.Mode{
	//	BaudRate: 9600,
	//	Parity:   serial.NoParity,
	//	DataBits: 8,
	//	StopBits: serial.OneStopBit,
	//}
	//sp, err := serial.Open(CNF.PMPinName, mode)
	//if err != nil {
	//	return nil, func() {}, err
	//}
	//
	//// Small read timeout so we can cancel quickly
	//if err := sp.SetReadTimeout(5 * time.Second); err != nil {
	//	log.Println("SetReadTimeout Warn:", err)
	//}
	//br := bufio.NewReader(sp)

	mode := &serial.Mode{
		BaudRate: 9600,
		DataBits: 8,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
	}
	readFrame := func(ctx context.Context) (PMS7003Data, error) {
		log.Println("Read GetPMS7003Reading...")
		defer log.Println("Read GetPMS7003Reading Done...")
		port, err := serial.Open(CNF.PMPinName, mode)
		if err != nil {
			return PMS7003Data{}, err
		}
		defer port.Close()

		// Seek header 0x42 0x4D
		one := make([]byte, 1)
		for {
			select {
			case <-ctx.Done():
				return PMS7003Data{}, ctx.Err()
			default:
			}

			// Seek header 0x42 0x4D
			if _, err := io.ReadFull(port, one); err != nil {
				log.Fatalf("read: %v", err)
			}
			if one[0] != 0x42 {
				continue
			}
			if _, err := io.ReadFull(port, one); err != nil {
				log.Fatalf("read: %v", err)
			}
			if one[0] != 0x4D {
				continue
			}

			// Read remaining 30 bytes (total frame length = 32)
			rest := make([]byte, 30)
			if _, err := io.ReadFull(port, rest); err != nil {
				// If we can't read a full frame, start over looking for the next header
				continue
			}
			frame := append([]byte{0x42, 0x4D}, rest...) // 32 bytes

			// Verify checksum: sum of bytes 0..29 (first 30 bytes) equals big-endian uint16 at bytes 30..31
			var sum uint32
			for i := 0; i < 30; i++ {
				sum += uint32(frame[i])
			}
			cs := binary.BigEndian.Uint16(frame[30:32])
			if uint16(sum&0xFFFF) != cs {
				// Bad frame; resync
				continue
			}

			// Decode values (big-endian 16-bit)
			// Offsets per PMS7003 datasheet:
			//  4..5: PM1.0 (CF=1), 6..7: PM2.5 (CF=1), 8..9: PM10 (CF=1)
			// 10..11: PM1.0 (ATM), 12..13: PM2.5 (ATM), 14..15: PM10 (ATM)
			pm1Atm := binary.BigEndian.Uint16(frame[10:12])
			pm25Atm := binary.BigEndian.Uint16(frame[12:14])
			pm10Atm := binary.BigEndian.Uint16(frame[14:16])
			fmt.Printf("Time: %s, PM1.0: %d µg/m³  PM2.5: %d µg/m³  PM10: %d µg/m³\n", time.Now().String(), pm1Atm, pm25Atm, pm10Atm)
			return PMS7003Data{
				PM1_0_CF1:  pm1Atm,
				PM2_5_CF1:  pm25Atm,
				PM10_0_CF1: pm10Atm,
			}, nil
			//
			//// Read a full 32-byte data frame.
			//// The PMS7003 frame is 32 bytes long, with a 2-byte header (0x42, 0x4d).
			//buffer := make([]byte, 32)
			//n, err := br.Read(buffer)
			//if err != nil {
			//	return PMS7003Data{}, err
			//	//log.Printf("Error reading from serial port: %v\n", err)
			//	//continue
			//}
			//
			//if n < 32 {
			//	continue // Wait for a full frame
			//}
			//
			//// Verify start characters (0x42, 0x4d) and frame length (0x00, 0x1c for 28 data bytes).
			//if buffer[0] != 0x42 || buffer[1] != 0x4d {
			//	continue // Discard invalid frame
			//}
			//
			//var data PMS7003Data
			//
			//// Parse the data frame according to the datasheet.
			//// The values are Big Endian (MSB first).
			//data.PM1_0_CF1 = binary.BigEndian.Uint16(buffer[4:6])
			//data.PM2_5_CF1 = binary.BigEndian.Uint16(buffer[6:8])
			//data.PM10_0_CF1 = binary.BigEndian.Uint16(buffer[8:10])
			//
			//data.PM1_0_ATM = binary.BigEndian.Uint16(buffer[10:12])
			//data.PM2_5_ATM = binary.BigEndian.Uint16(buffer[12:14])
			//data.PM10_0_ATM = binary.BigEndian.Uint16(buffer[14:16])
			//
			//data.Count_0_3um = binary.BigEndian.Uint16(buffer[16:18])
			//data.Count_0_5um = binary.BigEndian.Uint16(buffer[18:20])
			//data.Count_1_0um = binary.BigEndian.Uint16(buffer[20:22])
			//data.Count_2_5um = binary.BigEndian.Uint16(buffer[22:24])
			//data.Count_5_0um = binary.BigEndian.Uint16(buffer[24:26])
			//data.Count_10_0um = binary.BigEndian.Uint16(buffer[26:28])
			//
			//// Note: Checksum validation should be added for robust applications.
			//
			//fmt.Printf("--- PMS7003 Reading ---\n")
			//fmt.Printf("PM 1.0 (CF1): %d ug/m³\n", data.PM1_0_CF1)
			//fmt.Printf("PM 2.5 (CF1): %d ug/m³\n", data.PM2_5_CF1)
			//fmt.Printf("PM 10.0 (CF1): %d ug/m³\n", data.PM10_0_CF1)
			//fmt.Printf("PM 1.0 (Atmospheric): %d ug/m³\n", data.PM1_0_ATM)
			//fmt.Printf("PM 2.5 (Atmospheric): %d ug/m³\n", data.PM2_5_ATM)
			//fmt.Printf("PM 10.0 (Atmospheric): %d ug/m³\n", data.PM10_0_ATM)
			//fmt.Println("-----------------------")
			//
			//return data, nil

			//b, err := br.ReadByte()
			//if err != nil {
			//	return PMS7003Reading{}, err
			//}
			//if b != 0x42 {
			//	continue
			//}
			//b2, err := br.ReadByte()
			//if err != nil {
			//	return PMS7003Reading{}, err
			//}
			//if b2 != 0x4D {
			//	continue
			//}
			//// Read length (2 bytes)
			//lenHi, err := br.ReadByte()
			//if err != nil {
			//	return PMS7003Reading{}, err
			//}
			//lenLo, err := br.ReadByte()
			//if err != nil {
			//	return PMS7003Reading{}, err
			//}
			//frameLen := int(lenHi)<<8 | int(lenLo)
			//if frameLen <= 0 || frameLen > 1024 {
			//	// invalid; resync
			//	continue
			//}
			//
			//// Read payload + checksum
			//// payload N bytes + checksum 2 = frameLen bytes total after length field
			//buf := make([]byte, frameLen)
			//if _, err := io.ReadFull(br, buf); err != nil {
			//	return PMS7003Reading{}, err
			//}
			//
			//// Verify checksum: sum(header..payload) == checksum (big endian)
			//sum := uint16(0x42) + uint16(0x4D) + uint16(lenHi) + uint16(lenLo)
			//for i := 0; i < frameLen-2; i++ { // exclude checksum itself
			//	sum += uint16(buf[i])
			//}
			//chk := uint16(buf[frameLen-2])<<8 | uint16(buf[frameLen-1])
			//if sum != chk {
			//	// bad frame; continue seeking
			//	continue
			//}
			//
			//// Payload layout (bytes are big-endian pairs):
			////  0-1: PM1.0 CF=1    2-3: PM2.5 CF=1   4-5: PM10 CF=1
			////  6-7: PM1.0 ambient 8-9: PM2.5 amb   10-11: PM10 amb
			//// ... (rest are particle counts)
			//if frameLen < 12+2 { // need at least ambient triplet present
			//	continue
			//}
			//pm1 := int(buf[6])<<8 | int(buf[7])
			//pm25 := int(buf[8])<<8 | int(buf[9])
			//pm10 := int(buf[10])<<8 | int(buf[11])
			//
			//return PMS7003Reading{PM1_0: pm1, PM2_5: pm25, PM10: pm10}, nil
		}
	}

	//closer := func() { _ = sp.Close() }
	//closer := func() { log.Println("Close PMS7003Reader error: ", f.Close()) }
	return readFrame, func() {

	}, nil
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

func GetGPSReader() (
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
	br := bufio.NewReader(port)

	reader := func(ctx context.Context) (GPSFix, error) {
		log.Println("Read GetGPSReader...")
		defer log.Println("Read GetGPSReader Done...")
		var latest GPSFix
		deadline := time.Now().Add(2 * time.Second)
		for i := 0; i < 50; i++ {
			if time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return GPSFix{}, ctx.Err()
			default:
			}
			line, err := br.ReadString('\n')
			if err != nil {
				return GPSFix{}, err
			}
			s, err := nmea.Parse(line)
			if err != nil {
				continue
			}
			switch v := s.(type) {
			case nmea.RMC:
				if v.Validity == "A" {
					latest.Latitude = v.Latitude
					latest.Longitude = v.Longitude
					latest.HasFix = true
				}
			case nmea.GGA:
				latest.Latitude = v.Latitude
				latest.Longitude = v.Longitude
				latest.FixQuality = v.FixQuality
				latest.Satellites = int(v.NumSatellites)
				latest.AltitudeM = v.Altitude
				if v.FixQuality != "0" {
					latest.HasFix = true
				}
			}
			if latest.HasFix && latest.Latitude != 0 && latest.Longitude != 0 {
				return latest, nil
			}
		}
		return latest, nil
	}
	closer := func() { _ = port.Close() }
	return reader, closer, nil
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
		defer log.Println("Read GetSystemSnapshotReader Done...")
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
	TS     string       `json:"ts"`
	DHT    *DHTReading  `json:"dht,omitempty"`
	PM     *PMS7003Data `json:"pm,omitempty"`
	GPS    *GPSReading  `json:"gps,omitempty"`
	Net    *NetInfo     `json:"net,omitempty"`
	Sys    *SysInfo     `json:"sys,omitempty"`
	Power  *PowerInfo   `json:"power,omitempty"` // <— NEW
	Errors []string     `json:"errors,omitempty"`
}

type DHTReading struct {
	HumidityPct float64 `json:"humidity_pct"`
	TempC       float64 `json:"temp_c"`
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

// --- LED helpers (put near your other helpers) ---

// find an LED directory that exists on this model
func ledPaths() (act, pwr string) {
	candidatesAct := []string{"/sys/class/leds/ACT", "/sys/class/leds/led0", "/sys/class/leds/actpwr"} // last is rare
	for _, p := range candidatesAct {
		if _, err := os.Stat(p); err == nil {
			act = p
			break
		}
	}
	candidatesPwr := []string{"/sys/class/leds/PWR", "/sys/class/leds/led1"}
	for _, p := range candidatesPwr {
		if _, err := os.Stat(p); err == nil {
			pwr = p
			break
		}
	}
	return
}

func ledSetTrigger(ledDir, trig string) error {
	return os.WriteFile(ledDir+"/trigger", []byte(trig), 0o644)
}
func ledSetBrightness(ledDir string, on bool) error {
	if ledDir == "" {
		return nil
	}
	b := byte('0')
	if on {
		b = '1'
	}
	return os.WriteFile(ledDir+"/brightness", []byte{b}, 0o644)
}

// Blink once, ~100 ms
func blinkOnce(ledDir string, OnDuration ...time.Duration) {
	if ledDir == "" {
		return
	}
	if OnDuration == nil || len(OnDuration) == 0 {
		OnDuration = []time.Duration{500 * time.Millisecond}
	}
	log.Println("blinking ledDir:", ledDir)
	// put LED under manual control; try 'none' first, some models prefer 'gpio'
	err := ledSetTrigger(ledDir, "none")
	if err != nil {
		log.Println("error on blinking once, ledSetTrigger:", err)
	}
	if err := ledSetBrightness(ledDir, true); err == nil {
		time.Sleep(OnDuration[0])
		err = ledSetBrightness(ledDir, false)
		if err != nil {
			log.Println("error on blinking once, ledSetBrightness:", err)
		}
	} else {
		// fallback if 'none' fails on this model
		err = ledSetTrigger(ledDir, "gpio")
		if err != nil {
			log.Println("error on blinking once, ledSetTrigger, gpio:", err)
		}
		err = ledSetBrightness(ledDir, true)
		if err != nil {
			log.Println("error on blinking once, ledSetBrightness, true:", err)
		}
		time.Sleep(OnDuration[0])
		err = ledSetBrightness(ledDir, false)
		if err != nil {
			log.Println("error on blinking once, ledSetBrightness, false:", err)
		}
	}
}
