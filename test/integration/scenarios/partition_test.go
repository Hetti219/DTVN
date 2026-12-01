package scenarios

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Hetti219/DTVN/test/integration"
	"github.com/Hetti219/DTVN/test/integration/fixtures"
	"github.com/Hetti219/DTVN/test/integration/testutil"
)

// ticketState returns the state reported by a node, or "" when the ticket is
// missing or the response is malformed.
func ticketState(node *testutil.TestNode, ticketID string) string {
	ticketData, err := node.GetTicket(ticketID)
	if err != nil {
		return ""
	}
	data, ok := ticketData["data"].(map[string]interface{})
	if !ok {
		return ""
	}
	state, _ := data["State"].(string)
	return state
}

// countValidated counts nodes in the given groups reporting VALIDATED.
func countValidated(cluster *testutil.TestCluster, indices []int, ticketID string) int {
	count := 0
	for _, i := range indices {
		node, err := cluster.GetNode(i)
		if err != nil || !node.IsHealthy() {
			continue
		}
		if ticketState(node, ticketID) == "VALIDATED" {
			count++
		}
	}
	return count
}

// TestNetworkPartitionRecovery tests that the system can recover from a
// network partition without restarting any process.
func TestNetworkPartitionRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	cfg := integration.PartitionTestConfig()
	cfg.NumNodes = 9
	cfg.ConsensusWaitTime = 15 * time.Second

	clusterCfg := &testutil.ClusterConfig{
		NumNodes:        cfg.NumNodes,
		ByzantineNodes:  cfg.ByzantineNodes,
		BootstrapPort:   cfg.BootstrapPort,
		APIPortStart:    cfg.APIPortStart,
		P2PPortStart:    cfg.P2PPortStart,
		DataDir:         cfg.DataDir,
		LogsDir:         cfg.LogsDir,
		ValidatorBinary: cfg.ValidatorBinary,
	}

	cluster, err := testutil.NewTestCluster(clusterCfg)
	require.NoError(t, err, "Failed to create test cluster")

	defer func() {
		cluster.Stop()
		cluster.Cleanup()
	}()

	err = cluster.Start()
	require.NoError(t, err, "Failed to start cluster")
	time.Sleep(cfg.NodeStartupDelay)
	require.NoError(t, cluster.SeedTickets(), "Failed to seed tickets")

	fmt.Println("Testing network partition recovery (in-process)")

	// Phase 1: Validate a ticket before the partition.
	ticket1 := fixtures.GenerateTicket(cfg.TicketPrefix, 1)
	node, err := cluster.GetNode(1)
	require.NoError(t, err)

	require.NoError(t, node.ValidateTicket(ticket1.ID, ticket1.Data), "Pre-partition validation failed")
	require.NoError(t, cluster.WaitForConsensus(ticket1.ID, cfg.ConsensusWaitTime), "Pre-partition consensus failed")
	fmt.Println("✓ Phase 1: Pre-partition validation successful")

	// Phase 2: Partition majority (6 nodes) from minority (3 nodes) without
	// stopping any process.
	majority := []int{0, 1, 2, 3, 4, 5}
	minority := []int{6, 7, 8}
	require.NoError(t, cluster.PartitionNodes(majority, minority), "Failed to partition the network")
	time.Sleep(2 * time.Second)
	fmt.Println("✓ Phase 2: Network partitioned in-process")

	// Phase 3: The majority still has quorum and must commit.
	ticket2 := fixtures.GenerateTicket(cfg.TicketPrefix, 2)
	majorityNode, err := cluster.GetNode(1)
	require.NoError(t, err)
	require.NoError(t, majorityNode.ValidateTicket(ticket2.ID, ticket2.Data),
		"During-partition validation should succeed in the majority")

	time.Sleep(cfg.ConsensusWaitTime)

	requiredQuorum := testutil.QuorumSize(cfg.NumNodes)
	majorityValidated := countValidated(cluster, majority, ticket2.ID)
	minorityValidated := countValidated(cluster, minority, ticket2.ID)
	fmt.Printf("During partition: majority=%d/%d, minority=%d/%d (quorum %d)\n",
		majorityValidated, len(majority), minorityValidated, len(minority), requiredQuorum)

	assert.GreaterOrEqual(t, majorityValidated, requiredQuorum,
		"majority partition should reach consensus")
	assert.Less(t, minorityValidated, requiredQuorum,
		"minority partition must not reach consensus alone")
	fmt.Println("✓ Phase 3: Majority committed while the minority was isolated")

	// Phase 4: Heal the partition; discovery must reconnect the nodes.
	require.NoError(t, cluster.HealPartitions(majority, minority), "Failed to heal the partition")
	require.NoError(t, cluster.WaitForFullMesh(45*time.Second), "Nodes failed to reconnect after healing")
	fmt.Println("✓ Phase 4: Partition healed and full mesh restored")

	// Phase 5: State sync must reconcile the isolated nodes.
	require.Eventually(t, func() bool {
		for i := 0; i < cfg.NumNodes; i++ {
			n, err := cluster.GetNode(i)
			if err != nil || !n.IsHealthy() {
				return false
			}
			if ticketState(n, ticket2.ID) != "VALIDATED" {
				return false
			}
		}
		return true
	}, 45*time.Second, time.Second,
		"all nodes must converge on the state committed during the partition")

	consistency, err := cluster.CheckStateConsistency()
	require.NoError(t, err)
	fmt.Printf("Final state consistency: %.2f%%\n", consistency*100)
	assert.GreaterOrEqual(t, consistency, 0.85,
		"State consistency below threshold after partition recovery")
	fmt.Println("✓ Phase 5: State reconciliation successful")

	// Phase 6: New validations must work after recovery.
	ticket3 := fixtures.GenerateTicket(cfg.TicketPrefix, 3)
	require.NoError(t, majorityNode.ValidateTicket(ticket3.ID, ticket3.Data), "Post-recovery validation failed")
	require.NoError(t, cluster.WaitForConsensus(ticket3.ID, cfg.ConsensusWaitTime), "Post-recovery consensus failed")
	fmt.Println("✓ Phase 6: Post-recovery validation successful")
}

// TestSplitBrainScenario tests a 50/50 partition: neither side has quorum, so
// no ticket may be validated until the partition heals.
func TestSplitBrainScenario(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	cfg := integration.PartitionTestConfig()
	cfg.NumNodes = 10
	cfg.ConsensusWaitTime = 15 * time.Second

	clusterCfg := &testutil.ClusterConfig{
		NumNodes:        cfg.NumNodes,
		ByzantineNodes:  cfg.ByzantineNodes,
		BootstrapPort:   cfg.BootstrapPort,
		APIPortStart:    cfg.APIPortStart,
		P2PPortStart:    cfg.P2PPortStart,
		DataDir:         cfg.DataDir,
		LogsDir:         cfg.LogsDir,
		ValidatorBinary: cfg.ValidatorBinary,
	}

	cluster, err := testutil.NewTestCluster(clusterCfg)
	require.NoError(t, err, "Failed to create test cluster")

	defer func() {
		cluster.Stop()
		cluster.Cleanup()
	}()

	err = cluster.Start()
	require.NoError(t, err, "Failed to start cluster")
	time.Sleep(cfg.NodeStartupDelay)
	require.NoError(t, cluster.SeedTickets(), "Failed to seed tickets")

	fmt.Println("Testing split-brain scenario (50/50 partition, in-process)")

	groupA := []int{0, 1, 2, 3, 4}
	groupB := []int{5, 6, 7, 8, 9}
	require.NoError(t, cluster.PartitionNodes(groupA, groupB), "Failed to partition the network")
	time.Sleep(2 * time.Second)

	// The primary is in group A, but neither side has 2f+1 nodes.
	ticket := fixtures.GenerateTicket(cfg.TicketPrefix, 1)
	node, err := cluster.GetNode(0)
	require.NoError(t, err)

	err = node.ValidateTicket(ticket.ID, ticket.Data)
	t.Logf("validation in split cluster returned: %v", err)
	time.Sleep(2 * time.Second)

	requiredQuorum := testutil.QuorumSize(cfg.NumNodes)
	aValidated := countValidated(cluster, groupA, ticket.ID)
	bValidated := countValidated(cluster, groupB, ticket.ID)
	fmt.Printf("Split-brain validated counts: groupA=%d, groupB=%d, required=%d\n",
		aValidated, bValidated, requiredQuorum)

	assert.Less(t, aValidated, requiredQuorum, "Split partition must not reach consensus alone")
	assert.Less(t, bValidated, requiredQuorum, "Split partition must not reach consensus alone")
	fmt.Println("✓ No consensus reached in either split partition")

	// Heal and verify the cluster becomes live again.
	require.NoError(t, cluster.HealPartitions(groupA, groupB), "Failed to heal the partition")
	require.NoError(t, cluster.WaitForFullMesh(60*time.Second), "Nodes failed to reconnect after healing")

	require.NoError(t, node.ValidateTicket(ticket.ID, ticket.Data), "Validation must succeed after healing")
	require.NoError(t, cluster.WaitForConsensus(ticket.ID, cfg.ConsensusWaitTime),
		"Post-heal consensus failed")
	fmt.Println("✓ Split-brain healed and consensus restored")
}
