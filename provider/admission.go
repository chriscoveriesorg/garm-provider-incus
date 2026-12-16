// SPDX-License-Identifier: Apache-2.0
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

var admissionResult = regexp.MustCompile(`^admit (ok|report|refused|unreadable) ([a-z][a-z0-9_-]{0,62}) gap_bytes=(na|-?[0-9]{1,20})\n$`)

// Send only the profile selection and owner identity. Never forward user data.
type admissionRequest struct {
	Verb       string   `json:"verb"`
	Project    string   `json:"project"`
	Controller string   `json:"controller"`
	Pool       string   `json:"pool"`
	Profiles   []string `json:"profiles"`
}

func checkAdmission(reply []byte, err error) error {
	m := admissionResult.FindSubmatch(reply)
	if m == nil {
		return fmt.Errorf("admit unreadable owner-response")
	}
	switch string(m[1]) {
	case "refused", "unreadable":
		return fmt.Errorf("%s", bytes.TrimSpace(reply))
	case "ok", "report":
		if err == nil && (string(m[2]) == "healthy" || string(m[1]) == "report") {
			return nil
		}
	}
	return fmt.Errorf("admit unreadable owner-transport")
}

func (l *Incus) admit(ctx context.Context, args api.InstancesPost) error {
	path := l.cfg.RetirementHelper
	generation := args.Config[generationKey]
	if path == "" && generation == "" {
		return nil
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("admit unreadable owner-helper")
	}
	if !uuidPattern.MatchString(generation) || args.Config[controllerIDKeyName] != l.controllerID {
		return fmt.Errorf("admit refused controller-generation")
	}
	if args.Type != api.InstanceTypeContainer || len(args.Devices) != 0 || args.Ephemeral {
		return fmt.Errorf("admit refused root-override")
	}
	for k := range args.Config {
		if strings.HasPrefix(k, "limits.") || strings.HasPrefix(k, "raw.") || k == "boot.autostart" {
			return fmt.Errorf("admit refused profile-override")
		}
	}
	request := admissionRequest{"admit", projectName(l.cfg), l.controllerID, args.Config[poolIDKey], args.Profiles}
	var input bytes.Buffer
	if err := json.NewEncoder(&input).Encode(request); err != nil || input.Len() > 2048 {
		return fmt.Errorf("admit unreadable profile-request")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = []string{"LANG=C"}
	cmd.Stdin = &input
	out, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("admit unreadable owner-pipe")
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("admit unreadable owner-helper")
	}
	stop := context.AfterFunc(ctx, func() { _ = out.Close() })
	defer stop()
	reply, readErr := io.ReadAll(io.LimitReader(out, 161))
	if readErr != nil || len(reply) > 160 {
		cancel()
		_ = cmd.Wait()
		return fmt.Errorf("admit unreadable owner-response")
	}
	return checkAdmission(reply, cmd.Wait())
}
