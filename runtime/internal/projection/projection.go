// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package projection is what the drivers that record a sandbox's whole
// environment share: which of its variables are the driver's own.
package projection

import (
	"maps"

	"latere.ai/x/cella/egress"
	driver "latere.ai/x/cella/runtime"
)

// Carry is the environment an update leaves a sandbox with: next, which is
// the workload's own, and what the driver added to held when it projected the
// gateway and the token. No manifest sets those, so an update that leaves
// them out does not take them away.
func Carry(held, next map[string]string) map[string]string {
	out := map[string]string{}
	for _, name := range append(egress.ReservedEnv(), driver.TokenFileEnv) {
		if value, ok := held[name]; ok {
			out[name] = value
		}
	}
	maps.Copy(out, next)
	return out
}
