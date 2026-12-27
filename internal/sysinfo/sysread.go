package sysinfo

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	procMeminfoPath = "/proc/meminfo"
	procMountsPath  = "/proc/mounts"
	procStatPath    = "/proc/stat"
	procUptimePath  = "/proc/uptime"

	procDiskstatsPath = "/proc/diskstats"
	sectorSize        = 512

	// /proc/diskstats field indices.
	diskstatsName         = 2
	diskstatsReadOps      = 3
	diskstatsReadSectors  = 5
	diskstatsWriteOps     = 7
	diskstatsWriteSectors = 9

	// /proc/meminfo and /proc/mounts field indices.
	meminfoValue = 1
	mountsDevice = 0
	mountsPoint  = 1

	procRoutePath    = "/proc/net/route"
	defaultRouteDest = "00000000"

	// An IPv6 address is 8 colon-separated groups of 2 bytes.
	ipv6Groups    = 8
	ipv6GroupLen  = net.IPv6len / ipv6Groups
	ipv6GroupBits = ipv6GroupLen * 8

	linkSpeedPath = "/sys/class/net/%s/speed"
	netStatPath   = "/sys/class/net/%s/statistics/%s"
	thermalPath   = "/sys/class/thermal/thermal_zone0/temp"
	milliCPerC    = 1000

	cpuFreqPath    = "/sys/devices/system/cpu/cpu0/cpufreq/"
	cpuFreqCurPath = cpuFreqPath + "scaling_cur_freq"
	cpuFreqMinPath = cpuFreqPath + "cpuinfo_min_freq"
	cpuFreqMaxPath = cpuFreqPath + "cpuinfo_max_freq"
	kHzPerMHz      = 1000

	dietpiRunPath    = "/run/dietpi"
	dietpiAPTPath    = dietpiRunPath + "/.apt_updates"
	dietpiUpdatePath = dietpiRunPath + "/.update_available"

	vcioPath        = "/dev/vcio"
	vcioIoctlMagic  = 100
	tagGetThrottled = 0x00030046
	mailboxSuccess  = 0x80000000
)

// ioctlMailbox is the kernel's IOCTL_MBOX_PROPERTY, _IOWR(100, 0, char *).
// Its size field is the pointer size, so it differs between 32- and 64-bit.
const ioctlMailbox = 3<<30 | unsafe.Sizeof(uintptr(0))<<16 | vcioIoctlMagic<<8

type linuxReader struct {
	logger          *slog.Logger
	prevIdle        uint64
	prevTotal       uint64
	throttleFailing bool
}

// NewSystemReader creates a SystemReader that reads from Linux system files.
func NewSystemReader(logger *slog.Logger) SystemReader {
	return &linuxReader{logger: logger}
}

func (r *linuxReader) CPUPercent() float64 {
	f, err := os.Open(procStatPath)
	if err != nil {
		r.logger.Debug("failed to open /proc/stat", "err", err)
		return 0
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return 0
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0
	}

	var idle, total uint64
	for i, s := range fields[1:] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			continue
		}
		total += v
		if i == 3 || i == 4 { // idle and iowait
			idle += v
		}
	}

	deltaIdle := idle - r.prevIdle
	deltaTotal := total - r.prevTotal
	r.prevIdle = idle
	r.prevTotal = total

	if deltaTotal == 0 {
		return 0
	}
	return (1 - float64(deltaIdle)/float64(deltaTotal)) * 100
}

func (r *linuxReader) RAMPercent() float64 {
	f, err := os.Open(procMeminfoPath)
	if err != nil {
		r.logger.Debug("failed to open /proc/meminfo", "err", err)
		return 0
	}
	defer func() { _ = f.Close() }()

	var total, available uint64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			total = parseKBLine(line)
		case strings.HasPrefix(line, "MemAvailable:"):
			available = parseKBLine(line)
		}
		if total > 0 && available > 0 {
			break
		}
	}
	if total == 0 {
		return 0
	}
	return float64(total-available) / float64(total) * 100
}

func (r *linuxReader) Hostname() string {
	name, err := os.Hostname()
	if err != nil {
		r.logger.Debug("failed to read hostname", "err", err)
		return ""
	}
	return name
}

func (r *linuxReader) Uptime() time.Duration {
	data, err := os.ReadFile(procUptimePath)
	if err != nil {
		r.logger.Debug("failed to read /proc/uptime", "err", err)
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		r.logger.Debug("failed to parse uptime", "err", err)
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}

func (r *linuxReader) NetIOCounters(iface string) (rx, tx uint64) {
	rx = r.readUint64File(fmt.Sprintf(netStatPath, iface, "rx_bytes"))
	tx = r.readUint64File(fmt.Sprintf(netStatPath, iface, "tx_bytes"))
	return rx, tx
}

func (r *linuxReader) DiskIOCounters() (read, write, readOps, writeOps uint64) {
	f, err := os.Open(procDiskstatsPath)
	if err != nil {
		r.logger.Debug("failed to open /proc/diskstats", "err", err)
		return 0, 0, 0, 0
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) <= diskstatsWriteSectors {
			continue
		}
		if !isWholeDisk(fields[diskstatsName]) {
			continue
		}
		rOps, _ := strconv.ParseUint(fields[diskstatsReadOps], 10, 64)
		rSectors, _ := strconv.ParseUint(fields[diskstatsReadSectors], 10, 64)
		wOps, _ := strconv.ParseUint(fields[diskstatsWriteOps], 10, 64)
		wSectors, _ := strconv.ParseUint(fields[diskstatsWriteSectors], 10, 64)

		read += rSectors * sectorSize
		write += wSectors * sectorSize
		readOps += rOps
		writeOps += wOps
	}
	return read, write, readOps, writeOps
}

func (r *linuxReader) readUint64File(path string) uint64 {
	data, err := os.ReadFile(path)
	if err != nil {
		r.logger.Debug("failed to read file", "path", path, "err", err)
		return 0
	}
	v, _ := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return v
}

func parseKBLine(line string) uint64 {
	fields := strings.Fields(line)
	if len(fields) <= meminfoValue {
		return 0
	}
	v, _ := strconv.ParseUint(fields[meminfoValue], 10, 64)
	return v
}

// --- Direct system reads ---

func (r *linuxReader) Temperature() float64 {
	data, err := os.ReadFile(thermalPath)
	if err != nil {
		r.logger.Debug("failed to read temperature", "err", err)
		return 0
	}
	milliC, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		r.logger.Debug("failed to parse temperature", "err", err)
		return 0
	}
	return float64(milliC) / milliCPerC
}

func (r *linuxReader) DiskUsage() float64 {
	return aggregateDiskUsage()
}

func (r *linuxReader) DefaultInterface() string {
	f, err := os.Open(procRoutePath)
	if err != nil {
		r.logger.Debug("failed to open /proc/net/route", "err", err)
		return ""
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[1] == defaultRouteDest {
			return fields[0]
		}
	}
	return ""
}

func (r *linuxReader) InterfaceAddresses(name string) (ipv4, ipv6suffix string) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		r.logger.Debug("failed to get interface", "name", name, "err", err)
		return "", NoIPv6
	}
	addrs, err := iface.Addrs()
	if err != nil {
		r.logger.Debug("failed to get interface addresses", "name", name, "err", err)
		return "", NoIPv6
	}

	ipv6suffix = NoIPv6
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil {
			ipv4 = ip4.String()
		} else if ip6 := ipnet.IP.To16(); ip6 != nil && !ip6.IsLinkLocalUnicast() {
			ones, _ := ipnet.Mask.Size()
			var groups []string
			for g := ones / ipv6GroupBits; g < ipv6Groups; g++ {
				groups = append(groups, fmt.Sprintf("%x", binary.BigEndian.Uint16(ip6[g*ipv6GroupLen:])))
			}
			if len(groups) > 0 {
				ipv6suffix = "::" + strings.Join(groups, ":")
			}
		}
	}
	return ipv4, ipv6suffix
}

func (r *linuxReader) LinkSpeed(iface string) int {
	data, err := os.ReadFile(fmt.Sprintf(linkSpeedPath, iface))
	if err != nil {
		r.logger.Debug("failed to read link speed", "iface", iface, "err", err)
		return 0
	}
	speed, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		r.logger.Debug("failed to parse link speed", "iface", iface, "err", err)
		return 0
	}
	return max(speed, 0)
}

// --- Pi-specific reads ---

func (r *linuxReader) CPUFreq() CPUFreq {
	return CPUFreq{
		Cur: uint16(r.readUint64File(cpuFreqCurPath) / kHzPerMHz),
		Min: uint16(r.readUint64File(cpuFreqMinPath) / kHzPerMHz),
		Max: uint16(r.readUint64File(cpuFreqMaxPath) / kHzPerMHz),
	}
}

func (r *linuxReader) ThrottleStatus() (uint32, bool) {
	v, err := readThrottled()
	if err != nil {
		// Pi OS trixie and Ubuntu 26.04 keep /dev/vcio root-only (#78).
		if !r.throttleFailing {
			r.logger.Warn("failed to read throttle status", "err", err)
		}
		r.throttleFailing = true
		return 0, false
	}
	r.throttleFailing = false
	return v, true
}

func readThrottled() (uint32, error) {
	f, err := os.OpenFile(vcioPath, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	buf := [8]uint32{
		32,              // buffer size
		0,               // request code
		tagGetThrottled, // GET_THROTTLED
		4,               // value buffer size
		0,               // request/response indicator
		0,               // value (filled by firmware)
		0,               // end tag
		0,
	}

	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		ioctlMailbox,
		uintptr(unsafe.Pointer(&buf[0])),
	)
	if errno != 0 {
		return 0, fmt.Errorf("ioctl %#x: %w", ioctlMailbox, errno)
	}
	return parseThrottled(buf)
}

// parseThrottled requires a successful mailbox and a full 4-byte tag response before trusting the value.
func parseThrottled(buf [8]uint32) (uint32, error) {
	if buf[1] != mailboxSuccess {
		return 0, fmt.Errorf("mailbox response %#x", buf[1])
	}
	if buf[4]&mailboxSuccess == 0 || buf[4]&^mailboxSuccess < 4 {
		return 0, fmt.Errorf("tag response %#x", buf[4])
	}
	return buf[5], nil
}

func (r *linuxReader) DietPiStatus() DietPiStatus {
	if !isDietPi() {
		return DietPiNotInstalled
	}
	if _, err := os.Stat(dietpiUpdatePath); err == nil {
		return DietPiUpdateAvail
	}
	return DietPiUpToDate
}

func (r *linuxReader) APTUpdateCount() int {
	if !isDietPi() {
		return -1
	}
	data, err := os.ReadFile(dietpiAPTPath)
	if err != nil {
		return 0
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return count
}

// --- Private helpers ---

// isDietPi reports whether the system is running DietPi.
// Checked once and cached — can't change during program lifetime.
var isDietPi = sync.OnceValue(func() bool {
	_, err := os.Stat(dietpiRunPath)
	return err == nil
})

// aggregateDiskUsage computes the weighted disk usage percentage across
// the root filesystem and any sda/nvme mount points.
func aggregateDiskUsage() float64 {
	mounts := diskMountPoints()
	if len(mounts) == 0 {
		mounts = []string{"/"}
	}

	var totalSize, totalUsed uint64
	seen := make(map[string]bool)
	for _, mp := range mounts {
		if seen[mp] {
			continue
		}
		seen[mp] = true

		var stat syscall.Statfs_t
		if err := syscall.Statfs(mp, &stat); err != nil {
			continue
		}
		size := stat.Blocks * uint64(stat.Bsize)
		free := stat.Bavail * uint64(stat.Bsize)
		if size == 0 {
			continue
		}
		totalSize += size
		totalUsed += size - free
	}
	if totalSize == 0 {
		return 0
	}
	return float64(totalUsed) / float64(totalSize) * 100
}

// diskMountPoints returns mount points for root and sda/nvme devices.
func diskMountPoints() []string {
	result := []string{"/"}

	f, err := os.Open(procMountsPath)
	if err != nil {
		return result
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) <= mountsPoint {
			continue
		}
		dev := fields[mountsDevice]
		mp := fields[mountsPoint]
		if strings.Contains(dev, "/sda") || strings.Contains(dev, "/nvme") {
			result = append(result, mp)
		}
	}
	return result
}

// isWholeDisk returns true for whole-disk device names (not partitions).
func isWholeDisk(name string) bool {
	switch {
	case strings.HasPrefix(name, "sd") && len(name) == 3:
		return true // sda, sdb
	case strings.HasPrefix(name, "mmcblk") && !strings.Contains(name, "p"):
		return true // mmcblk0
	case strings.HasPrefix(name, "nvme") && strings.HasSuffix(name, "n1") && !strings.Contains(name, "p"):
		return true // nvme0n1
	}
	return false
}
