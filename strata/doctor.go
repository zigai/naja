package strata

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/zigai/strata"

	"github.com/zigai/naja/doctor"
)

const (
	checkIDConfigFile = "config.file"
	checkIDConfigKeys = "config.keys"
)

// DoctorOptions configures configuration and environment inspection for doctor reports.
//
//exhaustruct:optional
type DoctorOptions struct {
	AppName          string
	EnvPrefix        string
	NoConfig         bool
	ConfigPath       string
	ConfigPathSource string
	ExtraEnv         []string
}

// DoctorSnapshot holds discovered config paths, active environment variables, and
// configuration doctor checks produced by [DoctorInspect] or [DoctorForBinding].
type DoctorSnapshot struct {
	ConfigPaths []doctor.ConfigPath
	Env         map[string]string
	EnvSecrets  []string
	Checks      []doctor.CheckSpec
}

// DoctorForBinding inspects the configuration layers and environment variables for b
// independently of b.Metadata(), so doctor still runs and reports diagnostic details
// even when the config file is malformed or unreadable.
func DoctorForBinding[T any](b *Binding[T], opts DoctorOptions) DoctorSnapshot {
	var strataOpts []strata.Option

	if b != nil && b.inner != nil {
		if opts.AppName == "" && b.inner.Root() != nil {
			opts.AppName = b.inner.Root().Name()
		}

		if !opts.NoConfig && b.inner.NoConfig() {
			opts.NoConfig = true
		}

		if opts.ConfigPath == "" && b.inner.ConfigPath() != "" {
			opts.ConfigPath = b.inner.ConfigPath()
			if opts.ConfigPathSource == "" {
				opts.ConfigPathSource = b.inner.ConfigPathSource()
			}
		}

		strataOpts = b.inner.Options()

		if opts.EnvPrefix == "" {
			opts.EnvPrefix = strata.EnvPrefix(strataOpts...)
		}

		if cfgEnv := b.inner.ConfigEnvVar(); cfgEnv != "" &&
			!slices.Contains(opts.ExtraEnv, cfgEnv) {
			opts.ExtraEnv = append(slices.Clone(opts.ExtraEnv), cfgEnv)
		}
	}

	return DoctorInspect[T](opts, strataOpts...)
}

// DoctorInspect inspects configuration paths, environment variables (redacting secrets),
// and unknown keys for T without modifying disk state.
func DoctorInspect[T any](opts DoctorOptions, strataOpts ...strata.Option) DoctorSnapshot {
	if opts.EnvPrefix == "" {
		opts.EnvPrefix = strata.EnvPrefix(strataOpts...)
	}

	if opts.EnvPrefix != "" {
		cfgEnv := opts.EnvPrefix + "CONFIG"
		if !slices.Contains(opts.ExtraEnv, cfgEnv) {
			opts.ExtraEnv = append(slices.Clone(opts.ExtraEnv), cfgEnv)
		}
	}

	envMap, envSecrets := inspectEnv[T](opts)

	if opts.NoConfig {
		configPaths := skippedConfigPaths(opts, strataOpts)
		fileCheck := doctor.Check{
			ID:      checkIDConfigFile,
			Group:   doctor.GroupConfig,
			Status:  doctor.StatusSkip,
			Message: "--no-config",
		}
		skippedKeys := doctor.Check{
			ID:      checkIDConfigKeys,
			Group:   doctor.GroupConfig,
			Status:  doctor.StatusSkip,
			Needs:   checkIDConfigFile,
			Message: "needs " + checkIDConfigFile,
		}

		return DoctorSnapshot{
			ConfigPaths: configPaths,
			Env:         envMap,
			EnvSecrets:  envSecrets,
			Checks:      buildDoctorChecks(fileCheck, &skippedKeys),
		}
	}

	effectiveOpts, userPath, explicitPath := resolveInspectPaths(opts, strataOpts)
	_, meta, loadErr := strata.LoadWithMetadata[T](effectiveOpts...)

	var (
		configPaths []doctor.ConfigPath
		fileCheck   doctor.Check
		keysCheck   *doctor.Check
	)

	if loadErr == nil {
		configPaths = buildLoadedConfigPaths(meta, userPath, explicitPath, opts.ConfigPathSource)
		fileCheck = buildLoadedFileCheck(meta)

		if len(meta.ActiveFiles()) > 0 {
			kc := buildUnknownKeysCheck(meta)
			keysCheck = &kc
		}
	} else {
		configPaths = buildFailedConfigPaths[T](
			effectiveOpts,
			userPath,
			explicitPath,
			opts.ConfigPathSource,
			loadErr,
		)
		fileCheck = buildFailedFileCheck(explicitPath, userPath, loadErr)
		placeholder := doctor.Check{ID: checkIDConfigKeys, Group: doctor.GroupConfig}
		keysCheck = &placeholder
	}

	return DoctorSnapshot{
		ConfigPaths: configPaths,
		Env:         envMap,
		EnvSecrets:  envSecrets,
		Checks:      buildDoctorChecks(fileCheck, keysCheck),
	}
}

// ApplyDoctorSnapshot merges snap's config paths, environment entries, and secret
// variable names into report.
func ApplyDoctorSnapshot(report *doctor.Report, snap DoctorSnapshot) {
	if report == nil {
		return
	}

	if len(snap.ConfigPaths) > 0 {
		if report.Paths == nil {
			report.Paths = &doctor.Paths{}
		}

		report.Paths.Config = append(report.Paths.Config, snap.ConfigPaths...)
	}

	if len(snap.Env) > 0 {
		if report.Env == nil {
			report.Env = make(map[string]string, len(snap.Env))
		}

		maps.Copy(report.Env, snap.Env)
	}

	for _, secretName := range snap.EnvSecrets {
		if !slices.Contains(report.EnvSecrets, secretName) {
			report.EnvSecrets = append(report.EnvSecrets, secretName)
		}
	}
}

func collectSecretEnvNames(envVars []strata.EnvVar) map[string]struct{} {
	allSecretNames := make(map[string]struct{})

	for _, ev := range envVars {
		if !ev.IsSecret {
			continue
		}

		for _, name := range ev.Names {
			allSecretNames[name] = struct{}{}
		}
	}

	return allSecretNames
}

func inspectEnv[T any](opts DoctorOptions) (map[string]string, []string) {
	envVars := strata.EnvVars[T](opts.EnvPrefix)
	allSecretNames := collectSecretEnvNames(envVars)
	envMap := make(map[string]string)

	var envSecrets []string

	addSecret := func(name string) {
		if !slices.Contains(envSecrets, name) {
			envSecrets = append(envSecrets, name)
		}
	}

	for _, ev := range envVars {
		for _, name := range ev.Names {
			val, ok := os.LookupEnv(name)
			if !ok {
				continue
			}

			if ev.IsSecret {
				addSecret(name)
			} else {
				envMap[name] = val
			}

			break
		}
	}

	for _, extra := range opts.ExtraEnv {
		name := strings.TrimSpace(extra)
		if name == "" {
			continue
		}

		val, ok := os.LookupEnv(name)
		if !ok {
			continue
		}

		if _, isSecret := allSecretNames[name]; isSecret {
			addSecret(name)
			continue
		}

		envMap[name] = val
	}

	if len(envMap) == 0 {
		envMap = nil
	}

	return envMap, envSecrets
}

func buildEffectiveOpts(opts DoctorOptions, strataOpts []strata.Option) []strata.Option {
	effective := make([]strata.Option, 0, len(strataOpts)+3)
	if opts.AppName != "" {
		effective = append(effective, strata.WithAppName(opts.AppName))
	}

	if opts.EnvPrefix != "" {
		effective = append(effective, strata.WithEnvPrefix(opts.EnvPrefix))
	}

	effective = append(effective, strataOpts...)

	if opts.ConfigPath != "" {
		effective = append(effective, strata.WithPath(opts.ConfigPath))
	}

	return effective
}

func resolveInspectPaths(
	opts DoctorOptions,
	strataOpts []strata.Option,
) ([]strata.Option, string, string) {
	effective := buildEffectiveOpts(opts, strataOpts)

	userOpts := append(slices.Clone(effective), strata.WithOptionalPath(""))

	userPath, userErr := strata.EditPath(userOpts...)
	if userErr != nil {
		userPath = ""
	}

	explicitPath := opts.ConfigPath
	if explicitPath == "" {
		cand, err := strata.EditPath(effective...)
		if err == nil && cand != "" && cand != userPath {
			explicitPath = cand
		}
	}

	return effective, userPath, explicitPath
}

func skippedConfigPaths(opts DoctorOptions, strataOpts []strata.Option) []doctor.ConfigPath {
	_, userPath, explicitPath := resolveInspectPaths(opts, strataOpts)

	target := explicitPath
	if target == "" {
		target = userPath
	}

	if target == "" {
		return nil
	}

	return []doctor.ConfigPath{{
		Path:   target,
		Status: doctor.ConfigSkipped,
		Source: "--no-config",
	}}
}

func buildLoadedConfigPaths(
	meta *strata.Metadata,
	userPath string,
	explicitPath string,
	explicitSource string,
) []doctor.ConfigPath {
	active := meta.ActiveFiles()
	paths := make([]doctor.ConfigPath, 0, len(active)+1)
	hasUser := false
	hasExplicit := false

	for _, p := range active {
		src := ""
		if explicitPath != "" && p == explicitPath {
			hasExplicit = true
			src = explicitSource
		}

		if userPath != "" && p == userPath {
			hasUser = true
		}

		paths = append(paths, doctor.ConfigPath{
			Path:   p,
			Status: doctor.ConfigLoaded,
			Source: src,
		})
	}

	if userPath != "" && !hasUser {
		userEntry := doctor.ConfigPath{
			Path:   userPath,
			Status: doctor.ConfigNotFound,
		}

		if hasExplicit && len(paths) > 0 {
			insertAt := len(paths) - 1
			paths = slices.Insert(paths, insertAt, userEntry)
		} else {
			paths = append(paths, userEntry)
		}
	}

	return paths
}

func buildLoadedFileCheck(meta *strata.Metadata) doctor.Check {
	active := meta.ActiveFiles()
	if len(active) == 0 {
		return doctor.Check{
			ID:      checkIDConfigFile,
			Group:   doctor.GroupConfig,
			Status:  doctor.StatusInfo,
			Message: "no config file on disk; using defaults",
		}
	}

	return doctor.Check{
		ID:      checkIDConfigFile,
		Group:   doctor.GroupConfig,
		Status:  doctor.StatusOK,
		Message: "loaded " + strings.Join(active, ", "),
	}
}

func buildUnknownKeysCheck(meta *strata.Metadata) doctor.Check {
	unknown := meta.UnknownKeys()
	if len(unknown) == 0 {
		return doctor.Check{
			ID:      checkIDConfigKeys,
			Group:   doctor.GroupConfig,
			Status:  doctor.StatusOK,
			Message: "no unknown keys",
		}
	}

	details := make([]string, 0, len(unknown))
	for _, uk := range unknown {
		line := fmt.Sprintf("%q at %s:%d", uk.Key, uk.Path, uk.Line)
		if uk.Suggestion != "" {
			line = fmt.Sprintf("%s (did you mean %q?)", line, uk.Suggestion)
		}

		details = append(details, line)
	}

	msg := unknownConfigKeySingular
	if len(unknown) > 1 {
		msg = fmt.Sprintf("%d unknown keys in configuration", len(unknown))
	}

	return doctor.Check{
		ID:      checkIDConfigKeys,
		Group:   doctor.GroupConfig,
		Status:  doctor.StatusWarn,
		Message: msg,
		Details: details,
		Fix: &doctor.Fix{
			Manual: "Remove or rename unknown keys in your configuration file",
		},
	}
}

func buildFailedConfigPaths[T any](
	effectiveOpts []strata.Option,
	userPath string,
	explicitPath string,
	explicitSource string,
	loadErr error,
) []doctor.ConfigPath {
	var paths []doctor.ConfigPath

	if sysPath := extractSystemLayerPath(loadErr); sysPath != "" {
		paths = append(paths, doctor.ConfigPath{
			Path:   sysPath,
			Status: classifyConfigError(loadErr),
		})
	}

	var userStatus doctor.ConfigStatus

	if userPath != "" {
		userStatus = probeLayerStatus[T](userPath, effectiveOpts)
		paths = append(paths, doctor.ConfigPath{
			Path:   userPath,
			Status: userStatus,
		})
	}

	if explicitPath != "" {
		expStatus := probeLayerStatus[T](explicitPath, effectiveOpts)
		paths = append(paths, doctor.ConfigPath{
			Path:   explicitPath,
			Status: expStatus,
			Source: explicitSource,
		})
	}

	// If every probed path looked valid individually (e.g. a cross-layer validation failure),
	// reflect the failure on the attributed ConfigError source or highest-precedence layer.
	markCrossLayerFailure(paths, explicitPath, loadErr)

	return paths
}

func markCrossLayerFailure(paths []doctor.ConfigPath, explicitPath string, loadErr error) {
	for _, p := range paths {
		if p.Status == doctor.ConfigInvalid || p.Status == doctor.ConfigUnreadable ||
			(explicitPath != "" && p.Path == explicitPath && p.Status == doctor.ConfigNotFound) {
			return
		}
	}

	if cfgErr, ok := errors.AsType[*strata.ConfigError](loadErr); ok && cfgErr.Origin.Path != "" {
		for i := range paths {
			if paths[i].Path == cfgErr.Origin.Path {
				paths[i].Status = doctor.ConfigInvalid
				return
			}
		}
	}

	for i := len(paths) - 1; i >= 0; i-- {
		if paths[i].Status == doctor.ConfigLoaded {
			paths[i].Status = doctor.ConfigInvalid
			return
		}
	}
}

func probeLayerStatus[T any](path string, baseOpts []strata.Option) doctor.ConfigStatus {
	info, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return doctor.ConfigNotFound
		}

		return doctor.ConfigUnreadable
	}

	if info.IsDir() || !info.Mode().IsRegular() {
		return doctor.ConfigUnreadable
	}

	layerOpts := append(
		slices.Clone(baseOpts),
		strata.WithoutFileDiscovery(),
		strata.WithAppName(""),
		strata.WithPath(path),
	)
	if _, _, err := strata.LoadWithMetadata[T](layerOpts...); err != nil {
		return classifyConfigError(err)
	}

	return doctor.ConfigLoaded
}

func classifyConfigError(err error) doctor.ConfigStatus {
	if errors.Is(err, fs.ErrNotExist) {
		return doctor.ConfigNotFound
	}

	if errors.Is(err, fs.ErrPermission) ||
		errors.Is(err, strata.ErrPathIsDirectory) ||
		errors.Is(err, strata.ErrPathNotRegular) {
		return doctor.ConfigUnreadable
	}

	return doctor.ConfigInvalid
}

func extractSystemLayerPath(err error) string {
	if cfgErr, ok := errors.AsType[*strata.ConfigError](err); ok {
		if cfgErr.Origin.Source == strata.SourceSystem && cfgErr.Origin.Path != "" {
			return cfgErr.Origin.Path
		}
	}

	const (
		prefix = "apply configuration layer "
		marker = " (system): "
	)

	msg := err.Error()

	_, rest, hasPrefix := strings.Cut(msg, prefix)
	if !hasPrefix {
		return ""
	}

	path, _, hasMarker := strings.Cut(rest, marker)
	if !hasMarker {
		return ""
	}

	return strings.TrimSpace(path)
}

func buildFailedFileCheck(
	explicitPath string,
	userPath string,
	loadErr error,
) doctor.Check {
	target := explicitPath
	if cfgErr, ok := errors.AsType[*strata.ConfigError](loadErr); ok && cfgErr.Origin.Path != "" {
		target = cfgErr.Origin.Path
	}

	if target == "" {
		target = userPath
	}

	manual := "Fix syntax or validation errors in your configuration"

	if target != "" {
		switch classifyConfigError(loadErr) {
		case doctor.ConfigNotFound:
			manual = fmt.Sprintf("Create %s or remove --config", target)
		case doctor.ConfigUnreadable:
			manual = "Check permissions and file type for " + target
		case doctor.ConfigInvalid, doctor.ConfigLoaded, doctor.ConfigSkipped:
			manual = "Fix syntax or validation errors in " + target
		}
	}

	return doctor.Check{
		ID:      checkIDConfigFile,
		Group:   doctor.GroupConfig,
		Status:  doctor.StatusFail,
		Message: loadErr.Error(),
		Fix:     &doctor.Fix{Manual: manual},
	}
}

func buildDoctorChecks(fileCheck doctor.Check, keysCheck *doctor.Check) []doctor.CheckSpec {
	checks := []doctor.CheckSpec{
		{
			ID:    checkIDConfigFile,
			Group: doctor.GroupConfig,
			Run: func(_ context.Context) (doctor.Check, error) {
				return fileCheck, nil
			},
		},
	}

	if keysCheck != nil {
		kc := *keysCheck
		checks = append(checks, doctor.CheckSpec{
			ID:    checkIDConfigKeys,
			Group: doctor.GroupConfig,
			Needs: []string{checkIDConfigFile},
			Run: func(_ context.Context) (doctor.Check, error) {
				return kc, nil
			},
		})
	}

	return checks
}
