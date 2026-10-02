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
	"fmt"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/ec2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	awsv1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CredentialsSecretName is the CCO-managed Secret used only for read-only AWS network discovery.
const CredentialsSecretName = "machine-api-migration-aws-network-discovery" // #nosec G101 -- Kubernetes Secret name, not credentials.

var (
	// ErrNoMatchingSubnet indicates that an explicit subnet reference or filters did not resolve a subnet.
	ErrNoMatchingSubnet = errors.New("no subnet matches the machine subnet reference")
	// ErrMultipleMatchingSubnets indicates that filters resolved more than one subnet.
	ErrMultipleMatchingSubnets = errors.New("multiple subnets match the machine subnet reference")
	errMissingAccessKey        = errors.New("AWS network discovery credentials are missing aws_access_key_id")
	errMissingSecretKey        = errors.New("AWS network discovery credentials are missing aws_secret_access_key")
	errSubnetConflict          = errors.New("AWSCluster subnet conflicts with discovered metadata")
	errNoRouteTable            = errors.New("no explicit or main route table found for subnet")
	errUnexpectedVPC           = errors.New("subnet belongs to an unexpected VPC")
)

// Subnet is the read-only EC2 subnet metadata needed by CAPA.
type Subnet struct {
	ID               string
	VPCID            string
	AvailabilityZone string
}

// RouteTable is the read-only EC2 route-table metadata needed to classify a subnet.
type RouteTable struct {
	ID           string
	Associations []RouteTableAssociation
	Routes       []Route
}

// RouteTableAssociation identifies a subnet association or the VPC main association.
type RouteTableAssociation struct {
	SubnetID string
	Main     bool
}

// Route contains the gateway target used to determine whether a subnet is public.
type Route struct {
	GatewayID string
}

// DiscoveryClient exposes only the read-only EC2 calls required for subnet discovery.
type DiscoveryClient interface {
	DescribeSubnets(context.Context, []awsv1.Filter, string, string) ([]Subnet, error)
	DescribeRouteTables(context.Context, string) ([]RouteTable, error)
}

// ClientFactory creates a read-only AWS network discovery client for a region.
type ClientFactory interface {
	New(context.Context, string) (DiscoveryClient, error)
}

// Factory creates discovery clients using the dedicated CCO-managed credentials Secret.
type Factory struct {
	Client    client.Client
	Namespace string
}

// New returns a read-only discovery client for region.
func (f Factory) New(ctx context.Context, region string) (DiscoveryClient, error) {
	secret := &corev1.Secret{}
	if err := f.Client.Get(ctx, client.ObjectKey{Namespace: f.Namespace, Name: CredentialsSecretName}, secret); err != nil {
		return nil, fmt.Errorf("getting AWS network discovery credentials: %w", err)
	}

	accessKey, ok := secret.Data["aws_access_key_id"]
	if !ok || len(accessKey) == 0 {
		return nil, errMissingAccessKey
	}

	secretKey, ok := secret.Data["aws_secret_access_key"]
	if !ok || len(secretKey) == 0 {
		return nil, errMissingSecretKey
	}

	sess, err := session.NewSession(&aws.Config{
		Region:      aws.String(region),
		Credentials: credentials.NewStaticCredentials(string(accessKey), string(secretKey), ""),
	})
	if err != nil {
		return nil, fmt.Errorf("creating AWS network discovery session: %w", err)
	}

	return ec2Client{client: ec2.New(sess)}, nil
}

type ec2Client struct {
	client *ec2.EC2
}

// DescribeSubnets returns subnets matching the requested ID or filters.
func (c ec2Client) DescribeSubnets(ctx context.Context, filters []awsv1.Filter, subnetID, availabilityZone string) ([]Subnet, error) {
	ec2Filters := make([]*ec2.Filter, 0, len(filters)+2)
	for _, filter := range filters {
		ec2Filters = append(ec2Filters, &ec2.Filter{Name: aws.String(filter.Name), Values: aws.StringSlice(filter.Values)})
	}

	if availabilityZone != "" {
		ec2Filters = append(ec2Filters, &ec2.Filter{Name: aws.String("availability-zone"), Values: aws.StringSlice([]string{availabilityZone})})
	}

	input := &ec2.DescribeSubnetsInput{Filters: ec2Filters}
	if subnetID != "" {
		input.SubnetIds = aws.StringSlice([]string{subnetID})
	}

	output, err := c.client.DescribeSubnetsWithContext(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("EC2 DescribeSubnets: %w", err)
	}

	subnets := make([]Subnet, 0, len(output.Subnets))
	for _, subnet := range output.Subnets {
		subnets = append(subnets, Subnet{
			ID:               aws.StringValue(subnet.SubnetId),
			VPCID:            aws.StringValue(subnet.VpcId),
			AvailabilityZone: aws.StringValue(subnet.AvailabilityZone),
		})
	}

	return subnets, nil
}

// DescribeRouteTables returns all route tables for vpcID.
func (c ec2Client) DescribeRouteTables(ctx context.Context, vpcID string) ([]RouteTable, error) {
	output, err := c.client.DescribeRouteTablesWithContext(ctx, &ec2.DescribeRouteTablesInput{
		Filters: []*ec2.Filter{{Name: aws.String("vpc-id"), Values: aws.StringSlice([]string{vpcID})}},
	})
	if err != nil {
		return nil, fmt.Errorf("EC2 DescribeRouteTables: %w", err)
	}

	routeTables := make([]RouteTable, 0, len(output.RouteTables))
	for _, routeTable := range output.RouteTables {
		result := RouteTable{ID: aws.StringValue(routeTable.RouteTableId)}
		for _, association := range routeTable.Associations {
			result.Associations = append(result.Associations, RouteTableAssociation{
				SubnetID: aws.StringValue(association.SubnetId),
				Main:     aws.BoolValue(association.Main),
			})
		}

		for _, route := range routeTable.Routes {
			result.Routes = append(result.Routes, Route{GatewayID: aws.StringValue(route.GatewayId)})
		}

		routeTables = append(routeTables, result)
	}

	return routeTables, nil
}

// EnsureSubnet resolves the subnet requested by a public-IP machineSpec and appends its CAPA metadata
// to awsCluster. Private subnet references and existing entries are never modified.
//
//nolint:funlen
func EnsureSubnet(ctx context.Context, kubeClient client.Client, factory ClientFactory, region, availabilityZone string, machineSpec awsv1.AWSMachineSpec, awsCluster *awsv1.AWSCluster) error {
	if !ptr.Deref(machineSpec.PublicIP, false) || machineSpec.Subnet == nil {
		return nil
	}

	reference := machineSpec.Subnet
	if reference.ID == nil && len(reference.Filters) == 0 {
		return nil
	}

	discoveryClient, err := factory.New(ctx, region)
	if err != nil {
		return fmt.Errorf("creating AWS network discovery client: %w", err)
	}

	subnetID := ptr.Deref(reference.ID, "")

	subnets, err := discoveryClient.DescribeSubnets(ctx, reference.Filters, subnetID, availabilityZone)
	if err != nil {
		return fmt.Errorf("describing AWS subnets: %w", err)
	}

	if len(subnets) == 0 {
		return ErrNoMatchingSubnet
	}

	if len(subnets) != 1 {
		return fmt.Errorf("%w: found %d", ErrMultipleMatchingSubnets, len(subnets))
	}

	subnet := subnets[0]
	if expectedVPCID := awsCluster.Spec.NetworkSpec.VPC.ID; expectedVPCID != "" && subnet.VPCID != expectedVPCID {
		return fmt.Errorf("%w: subnet %q belongs to VPC %q, expected %q", errUnexpectedVPC, subnet.ID, subnet.VPCID, expectedVPCID)
	}

	routeTables, err := discoveryClient.DescribeRouteTables(ctx, subnet.VPCID)
	if err != nil {
		return fmt.Errorf("describing route tables for subnet %q: %w", subnet.ID, err)
	}

	routeTable, err := effectiveRouteTable(subnet.ID, routeTables)
	if err != nil {
		return err
	}

	discovered := awsv1.SubnetSpec{
		ID:               subnet.ID,
		AvailabilityZone: subnet.AvailabilityZone,
		IsPublic:         routeTableIsPublic(routeTable),
		RouteTableID:     ptr.To(routeTable.ID),
	}
	for _, existing := range awsCluster.Spec.NetworkSpec.Subnets {
		if existing.ID != discovered.ID {
			continue
		}

		if existing.IsPublic != discovered.IsPublic || (existing.AvailabilityZone != "" && existing.AvailabilityZone != discovered.AvailabilityZone) {
			return fmt.Errorf("%w for subnet %q: existing isPublic=%t availabilityZone=%q, discovered isPublic=%t availabilityZone=%q",
				errSubnetConflict, discovered.ID, existing.IsPublic, existing.AvailabilityZone, discovered.IsPublic, discovered.AvailabilityZone)
		}

		return nil
	}

	before := awsCluster.DeepCopy()

	awsCluster.Spec.NetworkSpec.Subnets = append(awsCluster.Spec.NetworkSpec.Subnets, discovered)
	if err := kubeClient.Patch(ctx, awsCluster, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("adding discovered subnet %q to AWSCluster: %w", discovered.ID, err)
	}

	return nil
}

func effectiveRouteTable(subnetID string, routeTables []RouteTable) (RouteTable, error) {
	for _, routeTable := range routeTables {
		for _, association := range routeTable.Associations {
			if association.SubnetID == subnetID {
				return routeTable, nil
			}
		}
	}

	for _, routeTable := range routeTables {
		for _, association := range routeTable.Associations {
			if association.Main {
				return routeTable, nil
			}
		}
	}

	return RouteTable{}, fmt.Errorf("%w %q", errNoRouteTable, subnetID)
}

func routeTableIsPublic(routeTable RouteTable) bool {
	for _, route := range routeTable.Routes {
		if len(route.GatewayID) > 4 && route.GatewayID[:4] == "igw-" {
			return true
		}
	}

	return false
}
