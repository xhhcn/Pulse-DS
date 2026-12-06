package main

import "testing"

// The drive's own report: its full model (lsblk without udev cuts a SATA
// model to 16 characters), firmware, whether it spins, and the SAS fields.
func TestParseSmartctlJSONIdentityAndSAS(t *testing.T) {
	sata := DiskHardware{Model: "WDC WD40EFRX-68N", Type: "ssd"}
	if !parseSmartctlJSON([]byte(`{"model_name":"WDC WD40EFRX-68N32N0","serial_number":"WD-WCC7K1234567","firmware_version":"82.00A82",
	  "rotation_rate":5400,"smart_status":{"passed":true},"temperature":{"current":34}}`), &sata) {
		t.Fatal("a full report must count as read")
	}
	if sata.Model != "WDC WD40EFRX-68N32N0" || sata.Serial != "WD-WCC7K1234567" || sata.Firmware != "82.00A82" || sata.Type != "hdd" {
		t.Fatalf("sata identity: %+v", sata)
	}

	ssd := DiskHardware{Model: "Samsung SSD 870 EVO 1TB", Serial: "S6P", Type: "hdd"}
	parseSmartctlJSON([]byte(`{"model_name":"Other Model","serial_number":"X","rotation_rate":0,"smart_status":{"passed":true}}`), &ssd)
	if ssd.Type != "ssd" || ssd.Model != "Samsung SSD 870 EVO 1TB" || ssd.Serial != "S6P" {
		t.Fatalf("a model or serial lsblk read stays; the rotation corrects the type: %+v", ssd)
	}

	nvme := DiskHardware{Type: "nvme"}
	parseSmartctlJSON([]byte(`{"model_name":"INTEL SSDPE2KX040T8","firmware_version":"VDV10131","smart_status":{"passed":true},
	  "nvme_smart_health_information_log":{"percentage_used":3}}`), &nvme)
	if nvme.Type != "nvme" || nvme.Firmware != "VDV10131" || nvme.WearPct == nil || *nvme.WearPct != 3 {
		t.Fatalf("nvme: %+v", nvme)
	}

	sas := DiskHardware{Type: "ssd"}
	parseSmartctlJSON([]byte(`{"model_name":"SEAGATE ST4000NM0023","scsi_revision":"0004","serial_number":"Z1Z0ABCD","rotation_rate":7200,
	  "smart_status":{"passed":true},"temperature":{"current":31},"scsi_grown_defect_list":1873}`), &sas)
	if sas.Type != "hdd" || sas.Firmware != "0004" || sas.Model != "SEAGATE ST4000NM0023" || sas.Reallocated == nil || *sas.Reallocated != 1873 {
		t.Fatalf("sas hdd: %+v", sas)
	}

	sasSSD := DiskHardware{Type: "ssd"}
	parseSmartctlJSON([]byte(`{"smart_status":{"passed":true},"scsi_grown_defect_list":0,"scsi_percentage_used_endurance_indicator":97,
	  "endurance_used":{"current_percent":97}}`), &sasSSD)
	if sasSSD.WearPct == nil || *sasSSD.WearPct != 97 || sasSSD.Reallocated == nil || *sasSSD.Reallocated != 0 {
		t.Fatalf("sas ssd: %+v", sasSSD)
	}
	newer := DiskHardware{Type: "ssd"}
	parseSmartctlJSON([]byte(`{"smart_status":{"passed":true},"endurance_used":{"current_percent":12}}`), &newer)
	if newer.WearPct == nil || *newer.WearPct != 12 {
		t.Fatalf("smartctl 7.4+ endurance: %+v", newer)
	}

	// -n standby: a drive asleep is not read, and says so only in a message.
	asleep := DiskHardware{Type: "hdd"}
	if parseSmartctlJSON([]byte(`{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY mode, exit(2)","severity":"information"}]},
	  "device":{"name":"/dev/sda","type":"sat"}}`), &asleep) {
		t.Fatal("a drive asleep must not count as read")
	}
	if asleep.SMARTStatus != "" || asleep.Firmware != "" {
		t.Fatalf("a drive asleep is left as it was: %+v", asleep)
	}
}

func TestCopySMARTCarriesTheDrivesIdentity(t *testing.T) {
	cached := DiskHardware{Model: "WDC WD40EFRX-68N32N0", Serial: "WD-1", Firmware: "82.00A82", Type: "hdd", SMARTStatus: "passed"}
	fresh := DiskHardware{Model: "WDC WD40EFRX-68N", Serial: "WD-1", Type: "ssd"}
	copySMART(&fresh, cached)
	if fresh.Model != cached.Model || fresh.Firmware != "82.00A82" || fresh.Type != "hdd" || fresh.SMARTStatus != "passed" {
		t.Fatalf("copySMART: %+v", fresh)
	}
	nv := DiskHardware{Type: "nvme"}
	copySMART(&nv, DiskHardware{Type: "ssd"})
	if nv.Type != "nvme" {
		t.Fatalf("an NVMe drive stays one: %+v", nv)
	}
}

func TestDiskSampleAtLeast(t *testing.T) {
	prev := diskSample{readIOs: 10, readSectors: 80, writeIOs: 5, writeSectors: 40, ioMs: 100}
	if !(diskSample{10, 80, 5, 40, 100}).atLeast(prev) || !(diskSample{11, 88, 6, 48, 120}).atLeast(prev) {
		t.Fatal("counters that did not go back are a rate")
	}
	if (diskSample{0, 0, 0, 0, 0}).atLeast(prev) || (diskSample{11, 88, 6, 48, 99}).atLeast(prev) {
		t.Fatal("a counter that went back is no rate")
	}
}

func TestNameDIMMSlots(t *testing.T) {
	// AMD AM4 boards name the slots of each channel alike.
	am4 := []DIMMInfo{{Locator: "DIMM 0", bank: "P0 CHANNEL A"}, {Locator: "DIMM 1", bank: "P0 CHANNEL A"},
		{Locator: "DIMM 0", bank: "P0 CHANNEL B"}, {Locator: "DIMM 1", bank: "P0 CHANNEL B"}}
	nameDIMMSlots(am4)
	if am4[0].Locator != "P0 CHANNEL A / DIMM 0" || am4[3].Locator != "P0 CHANNEL B / DIMM 1" {
		t.Fatalf("am4: %+v", am4)
	}
	// Distinct names stay as the board gives them.
	x11 := []DIMMInfo{{Locator: "DIMMA1", bank: "P0_Node0_Channel0_Dimm0"}, {Locator: "DIMMB1", bank: "P0_Node0_Channel1_Dimm0"}}
	nameDIMMSlots(x11)
	if x11[0].Locator != "DIMMA1" || x11[1].Locator != "DIMMB1" {
		t.Fatalf("x11: %+v", x11)
	}
}
