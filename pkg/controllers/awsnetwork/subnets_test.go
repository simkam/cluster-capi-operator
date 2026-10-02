/*
Copyright 2026 Red Hat, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package awsnetwork

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeFactory struct {
	client DiscoveryClient
	err    error
}

func (f fakeFactory) New(context.Context, string) (DiscoveryClient, error) {
	return f.client, f.err
}

type fakeDiscoveryClient struct {
	subnets     []Subnet
	routeTables []RouteTable
	err         error
}

func (f fakeDiscoveryClient) DescribeSubnets(context.Context, []awsv1.Filter, string, string) ([]Subnet, error) {
	return f.subnets, f.err
}

func (f fakeDiscoveryClient) DescribeRouteTables(context.Context, string) ([]RouteTable, error) {
	return f.routeTables, f.err
}

func TestEnsureSubnet(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(awsv1.AddToScheme(scheme)).To(Succeed())

	machineSpec := awsv1.AWSMachineSpec{
		PublicIP: ptr.To(true),
		Subnet:   &awsv1.AWSResourceReference{ID: ptr.To("subnet-public")},
	}
	discovery := fakeDiscoveryClient{
		subnets: []Subnet{{ID: "subnet-public", VPCID: "vpc-1", AvailabilityZone: "us-east-1a"}},
		routeTables: []RouteTable{{
			ID:           "rtb-main",
			Associations: []RouteTableAssociation{{Main: true}},
			Routes:       []Route{{GatewayID: "igw-123"}},
		}},
	}

	t.Run("does not add private subnet references", func(t *testing.T) {
		awsCluster := &awsv1.AWSCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsCluster).Build()
		privateMachineSpec := machineSpec
		privateMachineSpec.PublicIP = ptr.To(false)

		g.Expect(EnsureSubnet(context.Background(), kubeClient, fakeFactory{err: errors.New("must not create a discovery client")}, "us-east-1", "us-east-1a", privateMachineSpec, awsCluster)).To(Succeed())
		g.Expect(awsCluster.Spec.NetworkSpec.Subnets).To(BeEmpty())
	})

	t.Run("adds a subnet classified through the implicit main route table", func(t *testing.T) {
		awsCluster := &awsv1.AWSCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsCluster).Build()

		g.Expect(EnsureSubnet(context.Background(), kubeClient, fakeFactory{client: discovery}, "us-east-1", "us-east-1a", machineSpec, awsCluster)).To(Succeed())

		updated := &awsv1.AWSCluster{}
		g.Expect(kubeClient.Get(context.Background(), client.ObjectKeyFromObject(awsCluster), updated)).To(Succeed())
		g.Expect(updated.Spec.NetworkSpec.Subnets).To(Equal(awsv1.Subnets{{ID: "subnet-public", AvailabilityZone: "us-east-1a", IsPublic: true, RouteTableID: ptr.To("rtb-main")}}))
	})

	t.Run("preserves matching existing entries", func(t *testing.T) {
		awsCluster := &awsv1.AWSCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
			Spec:       awsv1.AWSClusterSpec{NetworkSpec: awsv1.NetworkSpec{Subnets: awsv1.Subnets{{ID: "subnet-public", AvailabilityZone: "us-east-1a", IsPublic: true}}}},
		}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsCluster).Build()

		g.Expect(EnsureSubnet(context.Background(), kubeClient, fakeFactory{client: discovery}, "us-east-1", "us-east-1a", machineSpec, awsCluster)).To(Succeed())
		g.Expect(awsCluster.Spec.NetworkSpec.Subnets).To(HaveLen(1))
	})

	t.Run("rejects a conflicting manual entry", func(t *testing.T) {
		awsCluster := &awsv1.AWSCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"},
			Spec:       awsv1.AWSClusterSpec{NetworkSpec: awsv1.NetworkSpec{Subnets: awsv1.Subnets{{ID: "subnet-public", AvailabilityZone: "us-east-1a", IsPublic: false}}}},
		}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsCluster).Build()

		err := EnsureSubnet(context.Background(), kubeClient, fakeFactory{client: discovery}, "us-east-1", "us-east-1a", machineSpec, awsCluster)
		g.Expect(err).To(MatchError(ContainSubstring("conflicts with discovered metadata")))
	})

	t.Run("rejects zero and multiple filter matches", func(t *testing.T) {
		awsCluster := &awsv1.AWSCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default"}}
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(awsCluster).Build()

		err := EnsureSubnet(context.Background(), kubeClient, fakeFactory{client: fakeDiscoveryClient{}}, "us-east-1", "", machineSpec, awsCluster)
		g.Expect(errors.Is(err, ErrNoMatchingSubnet)).To(BeTrue())

		err = EnsureSubnet(context.Background(), kubeClient, fakeFactory{client: fakeDiscoveryClient{subnets: []Subnet{{ID: "subnet-1"}, {ID: "subnet-2"}}}}, "us-east-1", "", machineSpec, awsCluster)
		g.Expect(errors.Is(err, ErrMultipleMatchingSubnets)).To(BeTrue())
	})
}

func TestEffectiveRouteTable(t *testing.T) {
	g := NewWithT(t)
	explicit := RouteTable{ID: "rtb-explicit", Associations: []RouteTableAssociation{{SubnetID: "subnet-1"}}, Routes: []Route{{GatewayID: "igw-1"}}}
	main := RouteTable{ID: "rtb-main", Associations: []RouteTableAssociation{{Main: true}}, Routes: []Route{{GatewayID: "nat-1"}}}

	routeTable, err := effectiveRouteTable("subnet-1", []RouteTable{main, explicit})
	g.Expect(err).To(Succeed())
	g.Expect(routeTable.ID).To(Equal("rtb-explicit"))
	g.Expect(routeTableIsPublic(routeTable)).To(BeTrue())

	routeTable, err = effectiveRouteTable("subnet-2", []RouteTable{main})
	g.Expect(err).To(Succeed())
	g.Expect(routeTable.ID).To(Equal("rtb-main"))
	g.Expect(routeTableIsPublic(routeTable)).To(BeFalse())

	_, err = effectiveRouteTable("subnet-3", nil)
	g.Expect(errors.Is(err, errNoRouteTable)).To(BeTrue())
}
