package naja

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja/term"
)

const versionInfoAnnotationKey = "naja.version_info"

// BindVersion registers -V, --version on root (leaving -v free) and prints version, commit,
// dirty state, and date. When --json or --format json is active, Execute prints JSON metadata.
func BindVersion(root *cobra.Command, info term.VersionInfo) {
	if root == nil {
		return
	}

	resolved := info.Resolve()
	formatted := resolved.Format()
	root.Version = formatted
	root.SetVersionTemplate(fmt.Sprintf("%s %s\n", root.DisplayName(), formatted))

	if encoded, err := json.Marshal(resolved); err == nil {
		setAnnotation(root, versionInfoAnnotationKey, string(encoded))
	}

	if existing := root.Flags().Lookup("version"); existing == nil {
		root.Flags().BoolP("version", "V", false, "Print version")
	} else {
		rewriteShorthands(root, func(f *pflag.Flag) string {
			if f == existing {
				return "V"
			}

			return f.Shorthand
		})

		existing.Usage = "Print version"
	}
}

func maybeApplyJSONVersionTemplate(root *cobra.Command, cfg execConfig) func() {
	if root == nil || root.Annotations[versionInfoAnnotationKey] == "" {
		return func() {}
	}

	if !isJSONMode(root, root, cfg) {
		return func() {}
	}

	var info term.VersionInfo
	if err := json.Unmarshal(
		[]byte(root.Annotations[versionInfoAnnotationKey]),
		&info,
	); err != nil {
		return func() {}
	}

	var buf bytes.Buffer
	if err := term.WriteJSON(&buf, info); err != nil {
		return func() {}
	}

	prev := root.VersionTemplate()
	root.SetVersionTemplate(buf.String())

	return func() {
		root.SetVersionTemplate(prev)
	}
}
