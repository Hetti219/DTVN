package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Build metadata injected via -ldflags by GoReleaser.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
	BuiltBy = "unknown"
)

// VersionString returns the build version information.
func VersionString() string {
	return fmt.Sprintf("%s (commit %s, built %s by %s)", Version, Commit, Date, BuiltBy)
}

// Byzantine behaviours exercised by the simulator.
const (
	behaviourEquivocate = "equivocate"
	behaviourInvalid    = "invalid-digest"
	behaviourWithhold   = "withhold"
	behaviourFork       = "fork"
	phasesPerRound      = 3 // PRE-PREPARE, PREPARE, COMMIT
	partitionHealRounds = 20
	progressPrintEvery  = 10
)

var byzantineBehaviours = []string{
	behaviourEquivocate,
	behaviourInvalid,
	behaviourWithhold,
	behaviourFork,
}

// Simulator simulates a network of validator nodes for testing
type Simulator struct {
	nodeCount        int
	byzantineCount   int
	ticketCount      int
	simulationTime   time.Duration
	networkLatency   time.Duration
	packetLoss       float64
	partitionEnabled bool
	stats            *SimulationStats
	honestNodes      []*SimulatedNode // cached honest node list (never changes)
	quorumThreshold  int
	partitioned      map[string]bool
	partitionUntil   int
	latencyTotalMs   float64
	latencySamples   int
}

// SimulationStats tracks simulation statistics
type SimulationStats struct {
	TotalTickets      int
	ValidatedTickets  int
	ConsumedTickets   int
	DisputedTickets   int
	ConsensusRounds   int
	SuccessfulRounds  int
	FailedRounds      int
	AverageLatencyMs  float64
	MessagesSent      int64
	MessagesReceived  int64
	PartitionEvents   int
	ViewChanges       int
	ByzantineDetected int
}

// SimulatedNode represents a simulated validator node
type SimulatedNode struct {
	ID           string
	IsByzantine  bool
	Behaviour    string
	TicketState  map[string]string
	ConsensusLog []ConsensusEntry
}

// ConsensusEntry represents a consensus log entry
type ConsensusEntry struct {
	Sequence  int
	TicketID  string
	Digest    string
	Operation string
	Timestamp time.Time
}

func main() {
	// Parse flags
	nodeCount := flag.Int("nodes", 7, "Number of validator nodes")
	byzantineCount := flag.Int("byzantine", 2, "Number of Byzantine nodes")
	ticketCount := flag.Int("tickets", 100, "Number of tickets to simulate")
	duration := flag.Duration("duration", 60*time.Second, "Simulation duration")
	latency := flag.Duration("latency", 50*time.Millisecond, "Network latency")
	packetLoss := flag.Float64("packet-loss", 0.01, "Packet loss rate (0.0-1.0)")
	enablePartition := flag.Bool("partition", false, "Enable network partitions")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(VersionString())
		return
	}

	// Validate Byzantine count (must be < n/3)
	maxByzantine := (*nodeCount - 1) / 3
	if *byzantineCount > maxByzantine {
		fmt.Printf("Error: Byzantine nodes (%d) exceeds maximum allowed (%d) for %d total nodes\n",
			*byzantineCount, maxByzantine, *nodeCount)
		os.Exit(1)
	}

	fmt.Println("=== Distributed Ticket Validation Network Simulator ===")
	fmt.Printf("Total Nodes: %d\n", *nodeCount)
	fmt.Printf("Byzantine Nodes: %d\n", *byzantineCount)
	fmt.Printf("Tickets: %d\n", *ticketCount)
	fmt.Printf("Duration: %v\n", *duration)
	fmt.Printf("Network Latency: %v\n", *latency)
	fmt.Printf("Packet Loss: %.2f%%\n", *packetLoss*100)
	fmt.Printf("Network Partitions: %v\n", *enablePartition)
	fmt.Println()

	sim := NewSimulator(&SimulatorConfig{
		NodeCount:        *nodeCount,
		ByzantineCount:   *byzantineCount,
		TicketCount:      *ticketCount,
		SimulationTime:   *duration,
		NetworkLatency:   *latency,
		PacketLoss:       *packetLoss,
		PartitionEnabled: *enablePartition,
	})

	if err := sim.Run(); err != nil {
		fmt.Printf("Simulation error: %v\n", err)
		os.Exit(1)
	}

	sim.PrintResults()
}

// SimulatorConfig holds simulator configuration
type SimulatorConfig struct {
	NodeCount        int
	ByzantineCount   int
	TicketCount      int
	SimulationTime   time.Duration
	NetworkLatency   time.Duration
	PacketLoss       float64
	PartitionEnabled bool
}

// NewSimulator creates a new simulator
func NewSimulator(cfg *SimulatorConfig) *Simulator {
	return &Simulator{
		nodeCount:        cfg.NodeCount,
		byzantineCount:   cfg.ByzantineCount,
		ticketCount:      cfg.TicketCount,
		simulationTime:   cfg.SimulationTime,
		networkLatency:   cfg.NetworkLatency,
		packetLoss:       cfg.PacketLoss,
		partitionEnabled: cfg.PartitionEnabled,
		stats: &SimulationStats{
			TotalTickets: cfg.TicketCount,
		},
		partitioned: make(map[string]bool),
	}
}

// Run runs the simulation
func (s *Simulator) Run() error {
	fmt.Println("Starting simulation...")

	nodes := s.createNodes()

	endTime := time.Now().Add(s.simulationTime)

	// Setup signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	for round := 0; round < s.ticketCount; round++ {
		select {
		case <-sigChan:
			fmt.Println("\nSimulation interrupted")
			return nil
		default:
		}

		if time.Now().After(endTime) {
			fmt.Println("\nSimulation timed out")
			return nil
		}

		ticketID := fmt.Sprintf("ticket-%d", round)
		s.runConsensusRound(nodes, ticketID, round)
		s.stats.ConsensusRounds = round + 1

		if (round+1)%progressPrintEvery == 0 || round+1 == s.ticketCount {
			fmt.Printf("\rProgress: %d/%d tickets | Rounds: %d | Success: %d | Failed: %d",
				round+1, s.ticketCount, s.stats.ConsensusRounds,
				s.stats.SuccessfulRounds, s.stats.FailedRounds)
		}

		// Small delay so progress is observable and the duration budget is
		// respected rather than burning through every round instantly.
		time.Sleep(10 * time.Millisecond)
	}

	fmt.Println()
	fmt.Println("All tickets processed")
	return nil
}

// createNodes creates simulated validator nodes and their Byzantine roles.
func (s *Simulator) createNodes() []*SimulatedNode {
	nodes := make([]*SimulatedNode, s.nodeCount)

	for i := 0; i < s.nodeCount; i++ {
		isByzantine := i < s.byzantineCount
		node := &SimulatedNode{
			ID:          fmt.Sprintf("node-%d", i),
			IsByzantine: isByzantine,
			TicketState: make(map[string]string),
		}
		if isByzantine {
			node.Behaviour = byzantineBehaviours[i%len(byzantineBehaviours)]
			fmt.Printf("Node %s configured as Byzantine (%s)\n", node.ID, node.Behaviour)
		}
		nodes[i] = node
	}

	s.honestNodes = make([]*SimulatedNode, 0, s.nodeCount-s.byzantineCount)
	for _, node := range nodes {
		if !node.IsByzantine {
			s.honestNodes = append(s.honestNodes, node)
		}
	}

	// PBFT quorum: 2f+1, with f the configured Byzantine count.
	s.quorumThreshold = 2*s.byzantineCount + 1
	return nodes
}

// runConsensusRound simulates one PBFT round: PRE-PREPARE, PREPARE and COMMIT,
// counting only votes whose digest matches the proposal.
func (s *Simulator) runConsensusRound(nodes []*SimulatedNode, ticketID string, round int) {
	digest := ticketDigest(ticketID)
	s.updatePartitionState(nodes, round)

	// Rotate the primary. If the elected primary is partitioned or withholding,
	// simulate a view change until a responsive node is found.
	primaryIdx := round % len(nodes)
	for attempts := 0; attempts < len(nodes); attempts++ {
		primary := nodes[primaryIdx]
		unavailable := s.partitioned[primary.ID] ||
			(primary.IsByzantine && primary.Behaviour == behaviourWithhold)
		if !unavailable {
			break
		}
		if primary.IsByzantine {
			s.stats.ByzantineDetected++
		}
		s.stats.ViewChanges++
		primaryIdx = (primaryIdx + 1) % len(nodes)
	}

	primary := nodes[primaryIdx]
	if s.partitioned[primary.ID] {
		s.stats.FailedRounds++
		return
	}

	// PRE-PREPARE + PREPARE: only reachable nodes that received the proposal
	// can prepare. Byzantine nodes vote according to their configured behaviour.
	prepared := make([]*SimulatedNode, 0, len(nodes))
	for _, node := range nodes {
		if s.partitioned[node.ID] {
			continue
		}
		if rand.Float64() < s.packetLoss { // #nosec G404 -- non-cryptographic random used for simulation logic
			s.stats.MessagesSent++
			continue
		}
		s.stats.MessagesSent++ // PRE-PREPARE
		s.stats.MessagesReceived++

		if node.IsByzantine {
			switch node.Behaviour {
			case behaviourWithhold:
				continue
			case behaviourInvalid:
				// Vote for a digest nobody proposed; it is never counted.
				s.stats.MessagesSent++
				s.stats.MessagesReceived++
				continue
			case behaviourEquivocate:
				// One correct vote plus one conflicting vote.
				s.stats.MessagesSent += 2
				s.stats.MessagesReceived += 2
				s.stats.ByzantineDetected++
			case behaviourFork:
				// Prepare correctly, then commit a conflicting value.
				s.stats.MessagesSent++
				s.stats.MessagesReceived++
			}
		} else {
			s.stats.MessagesSent++
			s.stats.MessagesReceived++
		}
		prepared = append(prepared, node)
	}

	if len(prepared) < s.quorumThreshold {
		s.stats.FailedRounds++
		return
	}

	// COMMIT phase: count commits for the proposed digest.
	commits := make([]*SimulatedNode, 0, len(prepared))
	for _, node := range prepared {
		if node.IsByzantine {
			switch node.Behaviour {
			case behaviourInvalid, behaviourFork:
				// Commit a digest nobody proposed; not counted.
				s.stats.MessagesSent++
				s.stats.MessagesReceived++
				s.stats.ByzantineDetected++
				continue
			case behaviourEquivocate:
				s.stats.MessagesSent += 2
				s.stats.MessagesReceived += 2
				s.stats.ByzantineDetected++
			}
		} else {
			s.stats.MessagesSent++
			s.stats.MessagesReceived++
		}
		commits = append(commits, node)
	}

	if len(commits) < s.quorumThreshold {
		s.stats.FailedRounds++
		return
	}

	// Successful round: commit on every node that sent a correct vote.
	for _, node := range commits {
		node.TicketState[ticketID] = "VALIDATED"
		node.ConsensusLog = append(node.ConsensusLog, ConsensusEntry{
			Sequence:  round,
			TicketID:  ticketID,
			Digest:    digest,
			Operation: "VALIDATE",
			Timestamp: time.Now(),
		})
	}

	s.stats.SuccessfulRounds++
	s.stats.ValidatedTickets = s.stats.SuccessfulRounds

	// End-to-end latency: three phases plus a small jitter.
	jitterMs := rand.Float64() * float64(s.networkLatency.Milliseconds()) // #nosec G404 -- non-cryptographic random used for simulation logic
	latencyMs := float64(phasesPerRound)*float64(s.networkLatency.Milliseconds()) + jitterMs
	s.latencyTotalMs += latencyMs
	s.latencySamples++
	s.stats.AverageLatencyMs = s.latencyTotalMs / float64(s.latencySamples)
}

// updatePartitionState occasionally marks a third of the nodes unreachable for
// a bounded number of rounds, then heals them.
func (s *Simulator) updatePartitionState(nodes []*SimulatedNode, round int) {
	if !s.partitionEnabled {
		return
	}

	if round >= s.partitionUntil {
		s.partitioned = make(map[string]bool)
	}

	if round < s.partitionUntil {
		return
	}

	if rand.Float64() < 0.05 { // #nosec G404 -- non-cryptographic random used for simulation logic
		s.stats.PartitionEvents++
		count := len(nodes) / 3
		if count < 1 {
			count = 1
		}
		for i := 0; i < count; i++ {
			s.partitioned[nodes[rand.Intn(len(nodes))].ID] = true // #nosec G404 -- non-cryptographic random used for simulation logic
		}
		s.partitionUntil = round + partitionHealRounds
	}
}

// ticketDigest returns the canonical digest for a simulated ticket.
func ticketDigest(ticketID string) string {
	sum := sha256.Sum256([]byte(ticketID))
	return hex.EncodeToString(sum[:])
}

// PrintResults prints simulation results in the format the supervisor parses.
func (s *Simulator) PrintResults() {
	fmt.Println("\n\n=== Simulation Results ===")
	fmt.Printf("Total Tickets: %d\n", s.stats.TotalTickets)
	fmt.Printf("Validated Tickets: %d\n", s.stats.ValidatedTickets)
	fmt.Printf("Consensus Rounds: %d\n", s.stats.ConsensusRounds)
	fmt.Printf("Successful Rounds: %d\n", s.stats.SuccessfulRounds)
	fmt.Printf("Failed Rounds: %d\n", s.stats.FailedRounds)

	successRate := 0.0
	if s.stats.ConsensusRounds > 0 {
		successRate = float64(s.stats.SuccessfulRounds) / float64(s.stats.ConsensusRounds) * 100
	}
	fmt.Printf("Success Rate: %.2f%%\n", successRate)
	fmt.Printf("Messages Sent: %d\n", s.stats.MessagesSent)
	fmt.Printf("Messages Received: %d\n", s.stats.MessagesReceived)
	fmt.Printf("Partition Events: %d\n", s.stats.PartitionEvents)
	fmt.Printf("View Changes: %d\n", s.stats.ViewChanges)
	fmt.Printf("Byzantine Detected: %d\n", s.stats.ByzantineDetected)
	fmt.Printf("Average Latency: %.2f\n", s.stats.AverageLatencyMs)
	fmt.Println()
}
