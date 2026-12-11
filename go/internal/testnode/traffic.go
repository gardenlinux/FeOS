// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package testnode

import (
	"google.golang.org/grpc"

	networkv1 "github.com/gardenlinux/feos/go/gen/feos/network/v1"
)

// trafficService is feosd's TrafficService on a node whose pods make no
// traffic: a stream of traffic records stays open and sends none, until
// its caller or the node ends it. A control plane that streams the
// records (the Kubernetes control plane's records.Streamer) keeps one
// stream per node, as with feosd, rather than retry an unimplemented one.
type trafficService struct {
	networkv1.UnimplementedTrafficServiceServer
}

func (trafficService) StreamTrafficRecords(_ *networkv1.StreamTrafficRecordsRequest, st grpc.ServerStreamingServer[networkv1.TrafficRecord]) error {
	<-st.Context().Done()
	return nil
}
