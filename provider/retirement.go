// SPDX-License-Identifier: Apache-2.0
package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/pkg/errors"
)

const generationKey = "user.runner-generation"
const retirementKey = "user.runner-retirement"

var uuidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var volumePattern = regexp.MustCompile(`^[A-Za-z0-9]{6}(-[A-Za-z0-9]{4}){5}-[A-Za-z0-9]{6}$`)

type retirementRequest struct {
	Project    string `json:"project"`
	Name       string `json:"name"`
	Controller string `json:"controller"`
	Pool       string `json:"pool"`
	Generation string `json:"generation"`
	UUID       string `json:"uuid"`
	Intent     string `json:"intent"`
}

func matchesVolume(intent, id string) bool {
	p := strings.Split(intent, ".")
	return len(p) == 3 && uuidPattern.MatchString(id) && p[0] == id && volumePattern.MatchString(p[1]) && (p[2] == "0" || p[2] == "1")
}

func (r retirementRequest) owns(i *api.Instance) bool {
	return i != nil && i.Name == r.Name && (i.Project == "" || i.Project == r.Project) &&
		i.Type == string(api.InstanceTypeContainer) && !i.Ephemeral &&
		i.Config[controllerIDKeyName] == r.Controller && i.Config[poolIDKey] == r.Pool &&
		i.Config[generationKey] == r.Generation && i.Config["volatile.uuid"] == r.UUID &&
		(i.Config[retirementKey] == "" || i.Config[retirementKey] == r.Intent)
}

func (r retirementRequest) stopped(i *api.InstanceFull) bool {
	return i != nil && r.owns(&i.Instance) && i.StatusCode == api.Stopped && i.State != nil && i.State.StatusCode == api.Stopped && i.State.Pid == 0
}

type fenceClient interface {
	GetInstance(string) (*api.Instance, string, error)
	UpdateInstance(string, api.InstancePut, string) (incus.Operation, error)
	HasExtension(string) bool
}

func (r retirementRequest) fence(ctx context.Context, cli InstanceServerInterface) error {
	c, ok := cli.(fenceClient)
	if !ok || !c.HasExtension("instance_protection_start") {
		return fmt.Errorf("start protection unavailable")
	}
	i, tag, err := c.GetInstance(r.Name)
	if err != nil || tag == "" || !r.owns(i) || i.StatusCode != api.Stopped || i.Config[retirementKey] != "" {
		return fmt.Errorf("state changed before fence")
	}
	put := i.Writable()
	put.Config[retirementKey] = r.Intent
	put.Config["security.protection.start"] = "true"
	op, err := c.UpdateInstance(r.Name, put, tag)
	if err != nil {
		return err
	}
	if err = op.WaitContext(ctx); err != nil {
		return err
	}
	live, _, err := cli.GetInstanceFull(r.Name)
	if err != nil || !r.stopped(live) || live.Config[retirementKey] != r.Intent || live.ExpandedConfig["security.protection.start"] != "true" {
		return fmt.Errorf("unconfirmed start protection")
	}
	return nil
}

// The whole owner exchange is one budget for both verbs: the helper's lock
// wait (20 s), a fresh work alarm after acquisition (22 s) and its interpreter
// start must fit inside it. The helper carries the same value as a named
// constant so neither side moves alone.
const ownerExchangeTimeout = 45 * time.Second

// The helper can prepare one identity or refuse. No device path crosses
// the interface. A connection loss after commit requires reconciliation.
func (r *retirementRequest) owner(ctx context.Context, path string, cli InstanceServerInterface, absent bool) error {
	recovery := r.Intent != ""
	if !filepath.IsAbs(path) {
		if recovery {
			return fmt.Errorf("missing recovery transport")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, ownerExchangeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = []string{"LANG=C"}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	if err = cmd.Start(); err != nil {
		if recovery {
			return err
		}
		return nil
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	stop := context.AfterFunc(ctx, func() { _ = out.Close() })
	defer stop()
	if err = json.NewEncoder(in).Encode(r); err != nil {
		return err
	}
	rd := bufio.NewReaderSize(out, 256)
	line, err := rd.ReadSlice('\n')
	if recovery {
		if err != nil || (string(line) != "gone\n" && (absent || string(line) != "released\n")) {
			return fmt.Errorf("storage release unconfirmed")
		}
		return nil
	}
	// No commit has been sent. A preflight refusal is an ordinary delete.
	if err != nil || string(line) == "skip\n" {
		return nil
	}
	token, ok := strings.CutPrefix(strings.TrimSuffix(string(line), "\n"), "ready ")
	if !ok || !matchesVolume(token, r.UUID) {
		return fmt.Errorf("malformed owner proposal")
	}
	if _, err = fmt.Fprintln(os.Stdout, "prepare", token); err != nil {
		return err
	}
	ack, err := bufio.NewReaderSize(os.Stdin, 256).ReadSlice('\n')
	if err != nil || string(ack) != "commit "+token+"\n" {
		return fmt.Errorf("retirement claim refused")
	}
	r.Intent = token
	if err = r.fence(ctx, cli); err != nil {
		// No commit was sent. The owner has not activated or changed a
		// volume. Revalidate the target and use ordinary deletion.
		return nil
	}
	if _, err = fmt.Fprintln(in, "commit", token); err != nil {
		return err
	}
	line, err = rd.ReadSlice('\n')
	if err != nil || (string(line) != "released\n" && string(line) != "skipped\n") {
		return fmt.Errorf("owner did not confirm release")
	}
	return nil
}

func (l *Incus) retire(ctx context.Context, cli InstanceServerInterface, name string) error {
	r := retirementRequest{Project: projectName(l.cfg), Name: name, Controller: l.controllerID, Pool: os.Getenv("GARM_POOL_ID"), Generation: os.Getenv("GARM_INSTANCE_GENERATION"), Intent: os.Getenv("GARM_RETIREMENT_INTENT")}
	reason := os.Getenv("GARM_RETIREMENT_REASON")
	if r.Controller == "" || r.Pool == "" || !uuidPattern.MatchString(r.Generation) || (reason != "delete" && reason != "failed-create") {
		return fmt.Errorf("missing retirement identity")
	}
	if r.Intent != "" {
		r.UUID = strings.SplitN(r.Intent, ".", 2)[0]
		if !matchesVolume(r.Intent, r.UUID) {
			return fmt.Errorf("invalid recovery identity")
		}
	}
	live, _, err := cli.GetInstanceFull(name)
	if err != nil {
		if !isNotFoundError(err) {
			return err
		}
		if r.Intent != "" {
			return r.owner(ctx, l.cfg.RetirementHelper, cli, true)
		}
		return nil
	}
	if live == nil {
		return fmt.Errorf("missing instance")
	}
	if r.Intent == "" {
		r.UUID = live.Config["volatile.uuid"]
	}
	if !uuidPattern.MatchString(r.UUID) || !r.owns(&live.Instance) {
		return fmt.Errorf("instance generation changed")
	}
	if !r.stopped(live) {
		if reason == "failed-create" || r.Intent != "" {
			return fmt.Errorf("refusing active or uncertain retirement")
		}
		if err = l.stopForDelete(ctx, name); err != nil && errors.Cause(err).Error() != errInstanceIsStopped.Error() {
			return err
		}
		live, _, err = cli.GetInstanceFull(name)
		if err != nil || !r.stopped(live) {
			return fmt.Errorf("stop unconfirmed")
		}
	}
	if r.Intent != "" || (len(live.Snapshots) == 0 && len(live.Backups) == 0 && live.ExpandedConfig["security.protection.delete"] != "true") {
		if err = r.owner(ctx, l.cfg.RetirementHelper, cli, false); err != nil {
			return err
		}
	}
	live, _, err = cli.GetInstanceFull(name)
	if err != nil || !r.stopped(live) {
		return fmt.Errorf("target changed before delete")
	}
	if err = removeInstance(cli, name); err != nil {
		return err
	}
	_, _, err = cli.GetInstanceFull(name)
	if err == nil || !isNotFoundError(err) {
		return fmt.Errorf("instance removal unconfirmed")
	}
	if r.Intent != "" {
		return r.owner(ctx, l.cfg.RetirementHelper, cli, true)
	}
	return nil
}
