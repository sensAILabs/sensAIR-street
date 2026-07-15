````sql
SELECT
    payload.time_unix      AS time_unix,
    payload.ts             AS ts,
    payload.scd.Humidity   AS dht_humidity,
    payload.scd.TempC      AS dht_temperature,
    payload.scd.CO2ppm     AS co2ppm,
    payload.sgp41.sraw_voc AS voc_raw,
    payload.sgp41.sraw_nox AS nox_raw,

    -- Updated Atmospheric PM fields
    payload.pm.PM1_0_ATM   AS pm1_0_atm,
    payload.pm.PM2_5_ATM   AS pm2_5_atm,
    payload.pm.PM10_0_ATM  AS pm10_0_atm,

    -- Added Standard (CF=1) PM fields
    payload.pm.PM1_0_Std   AS pm1_0_std,
    payload.pm.PM2_5_Std   AS pm2_5_std,
    payload.pm.PM10_0_Std  AS pm10_0_std,

    -- Added Raw Particle Counts fields
    payload.pm.Count0_3um  AS pm_count_0_3um,
    payload.pm.Count0_5um  AS pm_count_0_5um,
    payload.pm.Count1_0um  AS pm_count_1_0um,
    payload.pm.Count2_5um  AS pm_count_2_5um,
    payload.pm.Count5_0um  AS pm_count_5_0um,
    payload.pm.Count10_0um AS pm_count_10_0um,

    payload.gps.Latitude   AS latitude,
    payload.gps.Longitude  AS longitude,
    payload.gps.AltitudeM  AS altitude_m,
    payload.gps.Satellites AS satellites,
    payload.gps.FixQuality AS fix_quality,
    payload.gps.HasFix     AS has_fix,
    payload.gps.SpeedKnots AS speed_knots,
    payload.gps.SpeedKPH   AS speed_kph,
    payload.gps.TrackDeg   AS track_deg,
    payload.sys.LocalIP    AS local_ip,
    payload.sys.PublicIP   AS public_ip,
    payload.sys.CPUPct     AS cpu_pct,
    payload.sys.CPUTempC   AS cpu_temp_c,
    payload.sys.Load1      AS load1,
    payload.sys.Load5      AS load5,
    payload.sys.Load15     AS load15,
    payload.sys.MemTotalMB AS mem_total_mb,
    payload.sys.MemAvailMB AS mem_avail_mb,
    payload.sys.MemUsedMB  AS mem_used_mb,
    payload.sys.UptimeSec  AS uptime_sec,
    json_encode(payload.sys.Power) AS power,
    json_encode(payload.errors)    AS errors,
    -- extract device_id from the topic: "device/rpi-001" → "rpi-001"
    nth(2, tokens(topic, '/')) AS device_id
FROM
    "device/+"

````

then:

```sql
INSERT INTO readings (
    time,
    ts,
    time_unix,
    device_id,
    dht_humidity,
    dht_temperature,

    -- Updated Atmospheric columns
    pm1_0_atm,
    pm2_5_atm,
    pm10_0_atm,

    -- Added Standard columns
    pm1_0_std,
    pm2_5_std,
    pm10_0_std,

    -- Added Particle count columns
    pm_count_0_3um,
    pm_count_0_5um,
    pm_count_1_0um,
    pm_count_2_5um,
    pm_count_5_0um,
    pm_count_10_0um,

    latitude,
    longitude,
    altitude_m,
    satellites,
    fix_quality,
    has_fix,
    speed_knots,
    speed_kph,
    track_deg,
    local_ip,
    public_ip,
    cpu_pct,
    cpu_temp_c,
    load1,
    load5,
    load15,
    mem_total_mb,
    mem_avail_mb,
    mem_used_mb,
    uptime_sec,
    power,
    errors,
    co2ppm,
    nox_raw,
    voc_raw
) VALUES (
             to_timestamp(${time_unix}),
             ${ts},
             ${time_unix},
             ${device_id},
             ${dht_humidity},
             ${dht_temperature},

             -- Atmospheric placeholders
             ${pm1_0_atm},
             ${pm2_5_atm},
             ${pm10_0_atm},

             -- Standard placeholders
             ${pm1_0_std},
             ${pm2_5_std},
             ${pm10_0_std},

             -- Particle count placeholders
             ${pm_count_0_3um},
             ${pm_count_0_5um},
             ${pm_count_1_0um},
             ${pm_count_2_5um},
             ${pm_count_5_0um},
             ${pm_count_10_0um},

             ${latitude},
             ${longitude},
             ${altitude_m},
             ${satellites},
             ${fix_quality},
             ${has_fix},
             ${speed_knots},
             ${speed_kph},
             ${track_deg},
             ${local_ip},
             ${public_ip},
             ${cpu_pct},
             ${cpu_temp_c},
             ${load1},
             ${load5},
             ${load15},
             ${mem_total_mb},
             ${mem_avail_mb},
             ${mem_used_mb},
             ${uptime_sec},
             ${power}::jsonb,
             ${errors}::jsonb,
             ${co2ppm},
             ${nox_raw},
             ${voc_raw}
         )

```