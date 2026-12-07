/**
 * Standalone signaling server for the Nextcloud Spreed app.
 * Copyright (C) 2021 struktur AG
 *
 * @author Joachim Bauch <bauch@struktur.de>
 *
 * @license GNU AGPL version 3 or any later version
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */
package server

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/strukturag/nextcloud-spreed-signaling/v2/metrics"
)

var (
	statsMessagesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "signaling",
		Subsystem: "server",
		Name:      "messages_total",
		Help:      "The total number of signaling messages",
	}, []string{"type"})

	signalingStats = []prometheus.Collector{
		statsMessagesTotal,
	}
)

// getMessageTypeLabel returns the label to use for the "type" of the given
// client message type. Only known types are used directly to prevent clients
// from creating arbitrary (or invalid) label values.
func getMessageTypeLabel(messageType string) string {
	switch messageType {
	case "hello":
		fallthrough
	case "bye":
		fallthrough
	case "room":
		fallthrough
	case "message":
		fallthrough
	case "control":
		fallthrough
	case "internal":
		fallthrough
	case "transient":
		return messageType
	default:
		return "unknown"
	}
}

func RegisterStats() {
	metrics.RegisterAll(signalingStats...)
}
