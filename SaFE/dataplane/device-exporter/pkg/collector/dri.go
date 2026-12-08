/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package collector

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/device-exporter/pkg/model"
)

// driByPathRe matches "pci-0000:c1:00.0-card" / "pci-0002:00:01.0-render".
//
// The PCI domain is matched as four hex digits rather than a literal 0000. Most
// hosts only ever expose domain 0000, but the MI355 nodes put their GPUs on
// 0002 and 0003, and pinning the domain silently dropped every by-path entry
// there: the GPU path index came up empty, so every GPU binding was discarded
// at collection and only RDMA (which is mapped through sysfs, not this regex)
// ever reached the database.
var driByPathRe = regexp.MustCompile(`^pci-([0-9a-fA-F]{4}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-9])-?(card|render)?`)

// loadDriDevices walks <byPath> (a /dev/dri/by-path directory) and maps each
// PCIe BDF to its card / render character-device paths. The returned device
// paths are normalized to "/dev/dri/<name>" so they match the host paths seen
// in a container's runtime spec, regardless of where /dev/dri is mounted.
func loadDriDevices(byPath string) map[string]*model.DriDevice {
	deviceMap := map[string]*model.DriDevice{}

	err := filepath.WalkDir(byPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		matches := driByPathRe.FindStringSubmatch(name)
		if len(matches) != 3 {
			return nil
		}
		pciAddr := matches[1]
		role := matches[2]

		target, lerr := os.Readlink(filepath.Join(byPath, name))
		if lerr != nil {
			slog.Debug("failed to read dri symlink", "link", name, "error", lerr)
			return nil
		}
		// Normalize to the host device path ("/dev/dri/<basename>").
		hostPath := "/dev/dri/" + filepath.Base(filepath.Clean(target))

		if _, ok := deviceMap[pciAddr]; !ok {
			deviceMap[pciAddr] = &model.DriDevice{PCIAddr: pciAddr}
		}
		switch {
		case strings.HasPrefix(role, "card"):
			deviceMap[pciAddr].Card = hostPath
			deviceMap[pciAddr].CardID, _ = strconv.Atoi(strings.TrimPrefix(filepath.Base(hostPath), "card"))
		case strings.HasPrefix(role, "render"):
			deviceMap[pciAddr].Render = hostPath
		}
		return nil
	})
	if err != nil {
		slog.Error("failed to walk dri by-path", "path", byPath, "error", err)
	}
	return deviceMap
}
