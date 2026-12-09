// SPDX-License-Identifier: AGPL-3.0-or-later

// Package upstream is the gateway's client for one rclone serve webdav remote
// (ADR 0003). It speaks mutual TLS and can only produce six WebDAV methods
// (PROPFIND, GET, PUT, MKCOL, MOVE, DELETE) through Stat, List, Get, Put, Mkdir,
// Move and Delete. Failures are typed *Error values. Authorisation and path
// normalisation happen before this package (ADR 0004).
package upstream
