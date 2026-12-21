// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package auth

import "latere.ai/x/pkg/authkit/jwt"

// Authenticator is the listed issuers' validator behind the family's
// authkit.Authenticator, which is the shape latere.ai/x/pkg/authkit's
// conformance suite drives. It is the validator cellad runs, not a second one
// built for a test.
func (v *Verifier) Authenticator() *jwt.Authenticator {
	return jwt.NewAuthenticator(v.validator)
}
