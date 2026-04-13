package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"runtime"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

type RunConfig struct {
	MemMax    string
	PidsMax   string
	CPUQuota  string
	CPUPeriod string
	Command   []string
}

const (
	bridgeName     = "myctr0"
	bridgeCIDR     = "10.10.0.1/24"
	containerCIDR  = "10.10.0.2/24"
	containerGW    = "10.10.0.1"
	hostVethPrefix = "vethh"
	contVethPrefix = "vethc"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: myctr run [--mem bytes] [--pids N] [--cpu-max quota period] <cmd> [args...]")
	}

	switch os.Args[1] {
	case "run":
		cfg := parseRunArgs(os.Args[2:])
		run(cfg)
	case "child":
		child(os.Args[2:])
	default:
		log.Fatal("unknown command")
	}
}

func parseRunArgs(args []string) RunConfig {
	cfg := RunConfig{
		MemMax:    "",
		PidsMax:   "",
		CPUQuota:  "",
		CPUPeriod: "",
	}

	i := 0
	for i < len(args) {
		switch args[i] {
		case "--mem":
			if i+1 >= len(args) {
				log.Fatal("--mem requires a value")
			}
			cfg.MemMax = args[i+1]
			i += 2
		case "--pids":
			if i+1 >= len(args) {
				log.Fatal("--pids requires a value")
			}
			cfg.PidsMax = args[i+1]
			i += 2
		case "--cpu-max":
			if i+2 >= len(args) {
				log.Fatal("--cpu-max requires two values: quota period")
			}
			cfg.CPUQuota = args[i+1]
			cfg.CPUPeriod = args[i+2]
			i += 3
		default:
			cfg.Command = args[i:]
			if len(cfg.Command) == 0 {
				log.Fatal("missing command")
			}
			return cfg
		}
	}

	if len(cfg.Command) == 0 {
		log.Fatal("missing command")
	}

	return cfg
}

func run(cfg RunConfig) {
	fmt.Println("Running container...")

	childArgs := append([]string{"child"}, cfg.Command...)
	cmd := exec.Command("/proc/self/exe", childArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS |
			syscall.CLONE_NEWPID |
			syscall.CLONE_NEWNS,
	}

	if err := cmd.Start(); err != nil {
		log.Fatal(err)
	}

	cgroupPath, err := createCgroup(cmd.Process.Pid, cfg)
	if err != nil {
		_ = cmd.Process.Kill()
		log.Fatalf("failed to create cgroup: %v", err)
	}

	fmt.Printf("Child PID on host: %d\n", cmd.Process.Pid)
	fmt.Printf("Cgroup path: %s\n", cgroupPath)

	if err := setupNetworking(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		log.Fatalf("failed to setup networking: %v", err)
	}

	if err := cmd.Wait(); err != nil {
		log.Printf("container exited with error: %v", err)
	}

	if err := os.RemoveAll(cgroupPath); err != nil {
		log.Printf("warning: failed to remove cgroup %s: %v", cgroupPath, err)
	}
}

func child(cmdArgs []string) {
	fmt.Println("Inside container")

	if err := syscall.Sethostname([]byte("mycontainer")); err != nil {
		log.Fatal(err)
	}

	rootfs := "./rootfs"

	if err := syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); err != nil {
		log.Fatal(err)
	}

	if err := syscall.Chroot(rootfs); err != nil {
		log.Fatal(err)
	}

	if err := os.Chdir("/"); err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll("/proc", 0o755); err != nil {
		log.Fatal(err)
	}

	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		log.Fatal(err)
	}

	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS |
			syscall.CLONE_NEWPID |
			syscall.CLONE_NEWNS |
			syscall.CLONE_NEWNET,
	}

	if err := cmd.Run(); err != nil {
		log.Fatal(err)
	}
}

func createCgroup(pid int, cfg RunConfig) (string, error) {
	base := "/sys/fs/cgroup"
	groupName := "myctr-" + strconv.Itoa(pid)
	groupPath := filepath.Join(base, groupName)

	if err := os.Mkdir(groupPath, 0o755); err != nil {
		return "", fmt.Errorf("mkdir cgroup: %w", err)
	}

	cleanup := func(err error) (string, error) {
		_ = os.RemoveAll(groupPath)
		return "", err
	}

	if cfg.MemMax != "" {
		if err := os.WriteFile(filepath.Join(groupPath, "memory.max"), []byte(cfg.MemMax), 0o644); err != nil {
			return cleanup(fmt.Errorf("write memory.max: %w", err))
		}
	}

	if cfg.PidsMax != "" {
		if err := os.WriteFile(filepath.Join(groupPath, "pids.max"), []byte(cfg.PidsMax), 0o644); err != nil {
			return cleanup(fmt.Errorf("write pids.max: %w", err))
		}
	}

	if cfg.CPUQuota != "" && cfg.CPUPeriod != "" {
		value := cfg.CPUQuota + " " + cfg.CPUPeriod
		if err := os.WriteFile(filepath.Join(groupPath, "cpu.max"), []byte(value), 0o644); err != nil {
			return cleanup(fmt.Errorf("write cpu.max: %w", err))
		}
	}

	if err := os.WriteFile(filepath.Join(groupPath, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		return cleanup(fmt.Errorf("write cgroup.procs: %w", err))
	}

	return groupPath, nil
}

func setupNetworking(pid int) error {
	hostVeth := fmt.Sprintf("%s%d", hostVethPrefix, pid)
	contVeth := fmt.Sprintf("%s%d", contVethPrefix, pid)

	if err := ensureBridge(); err != nil {
		return fmt.Errorf("ensure bridge: %w", err)
	}

	if err := createVethPair(hostVeth, contVeth); err != nil {
		return fmt.Errorf("create veth pair: %w", err)
	}

	if err := attachHostVethToBridge(hostVeth); err != nil {
		return fmt.Errorf("attach host veth to bridge: %w", err)
	}

	if err := moveVethToContainer(pid, contVeth); err != nil {
		return fmt.Errorf("move veth to container: %w", err)
	}

	if err := configureContainerNetns(pid, contVeth); err != nil {
		return fmt.Errorf("configure container netns: %w", err)
	}

	return nil
}

func ensureBridge() error {
	link, err := netlink.LinkByName(bridgeName)
	if err == nil {
		// Bridge already exists; ensure IP and state
		addr, err := netlink.ParseAddr(bridgeCIDR)
		if err != nil {
			return err
		}

		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}

		found := false
		for _, a := range addrs {
			if a.IPNet.String() == addr.IPNet.String() {
				found = true
				break
			}
		}

		if !found {
			if err := netlink.AddrAdd(link, addr); err != nil && !os.IsExist(err) {
				return err
			}
		}

		return netlink.LinkSetUp(link)
	}

	br := &netlink.Bridge{
		LinkAttrs: netlink.LinkAttrs{
			Name: bridgeName,
		},
	}

	if err := netlink.LinkAdd(br); err != nil {
		return err
	}

	addr, err := netlink.ParseAddr(bridgeCIDR)
	if err != nil {
		return err
	}

	if err := netlink.AddrAdd(br, addr); err != nil {
		return err
	}

	if err := netlink.LinkSetUp(br); err != nil {
		return err
	}

	return nil
}

func createVethPair(hostVeth, contVeth string) error {
	la := netlink.NewLinkAttrs()
	la.Name = hostVeth

	veth := &netlink.Veth{
		LinkAttrs: la,
		PeerName:  contVeth,
	}

	if err := netlink.LinkAdd(veth); err != nil {
		return err
	}
	return nil
}

func attachHostVethToBridge(hostVeth string) error {
	hostLink, err := netlink.LinkByName(hostVeth)
	if err != nil {
		return err
	}

	br, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return err
	}

	if err := netlink.LinkSetMaster(hostLink, br); err != nil {
		return err
	}

	return netlink.LinkSetUp(hostLink)
}

func moveVethToContainer(pid int, contVeth string) error {
	link, err := netlink.LinkByName(contVeth)
	if err != nil {
		return err
	}

	return netlink.LinkSetNsPid(link, pid)
}

func configureContainerNetns(pid int, contVeth string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Save current namespace
	origNS, err := netns.Get()
	if err != nil {
		return err
	}
	defer origNS.Close()

	// Open target namespace from PID
	targetNS, err := netns.GetFromPid(pid)
	if err != nil {
		return err
	}
	defer targetNS.Close()

	// Enter container netns
	if err := netns.Set(targetNS); err != nil {
		return err
	}
	defer netns.Set(origNS)

	// Inside container netns, rename veth to eth0
	link, err := netlink.LinkByName(contVeth)
	if err != nil {
		return err
	}

	if err := netlink.LinkSetDown(link); err != nil {
		return err
	}

	if err := netlink.LinkSetName(link, "eth0"); err != nil {
		return err
	}

	link, err = netlink.LinkByName("eth0")
	if err != nil {
		return err
	}

	addr, err := netlink.ParseAddr(containerCIDR)
	if err != nil {
		return err
	}

	if err := netlink.AddrAdd(link, addr); err != nil {
		return err
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}

	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		return err
	}

	gw := net.ParseIP(containerGW)
	route := &netlink.Route{
		LinkIndex: link.Attrs().Index,
		Gw:        gw,
	}

	if err := netlink.RouteAdd(route); err != nil {
		return err
	}

	return nil
}
