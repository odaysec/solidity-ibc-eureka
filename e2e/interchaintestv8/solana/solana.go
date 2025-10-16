package solana

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/cosmos/solidity-ibc-eureka/e2e/v8/testvalues"
	relayertypes "github.com/cosmos/solidity-ibc-eureka/e2e/v8/types/relayer"
	ics26_router "github.com/cosmos/solidity-ibc-eureka/packages/go-anchor/ics26router"

	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/rpc"
	confirm "github.com/gagliardetto/solana-go/rpc/sendAndConfirmTransaction"
	"github.com/gagliardetto/solana-go/rpc/ws"
	"google.golang.org/protobuf/proto"

	"github.com/cosmos/interchaintest/v10/testutil"
)

type Solana struct {
	RPCClient *rpc.Client
	WSClient  *ws.Client
	Faucet    *solana.Wallet
}

func NewSolana(rpcURL, wsURL string, faucet *solana.Wallet) (Solana, error) {
	wsClient, err := ws.Connect(context.TODO(), wsURL)
	if err != nil {
		return Solana{}, err
	}

	return Solana{
		RPCClient: rpc.New(rpcURL),
		WSClient:  wsClient,
		Faucet:    faucet,
	}, nil
}

func NewLocalnetSolana(faucet *solana.Wallet) (Solana, error) {
	return NewSolana(rpc.LocalNet.RPC, rpc.LocalNet.WS, faucet)
}

// NewTransactionFromInstructions creates a new tx from the given transactions
func (s *Solana) NewTransactionFromInstructions(payerPubKey solana.PublicKey, instructions ...solana.Instruction) (*solana.Transaction, error) {
	recent, err := s.RPCClient.GetLatestBlockhash(context.TODO(), rpc.CommitmentFinalized)
	if err != nil {
		return nil, err
	}

	return solana.NewTransaction(
		instructions,
		recent.Value.Blockhash,
		solana.TransactionPayer(payerPubKey),
	)
}

// SignTx signs a transaction with the provided signers, broadcasts it, and confirms it is finalized.
func (s *Solana) SignAndBroadcastTx(ctx context.Context, tx *solana.Transaction, signers ...*solana.Wallet) (solana.Signature, error) {
	_, err := s.SignTx(ctx, tx, signers...)
	if err != nil {
		return solana.Signature{}, err
	}

	return s.BroadcastTx(ctx, tx)
}

// SignTx signs a transaction with the provided signers.
// It modifies the transaction in place and returns the signatures.
func (s *Solana) SignTx(ctx context.Context, tx *solana.Transaction, signers ...*solana.Wallet) ([]solana.Signature, error) {
	if len(signers) == 0 {
		return nil, fmt.Errorf("no signers provided")
	}

	signerFn := func(key solana.PublicKey) *solana.PrivateKey {
		keyIdx := slices.IndexFunc(signers, func(signer *solana.Wallet) bool {
			return signer.PublicKey().Equals(key)
		})
		if keyIdx == -1 {
			panic(fmt.Sprintf("signer %s not found in provided signers", key))
		}
		return &signers[keyIdx].PrivateKey
	}

	return tx.Sign(signerFn)
}

// Broadcasts and confirms a **signed** transaction.
func (s *Solana) BroadcastTx(ctx context.Context, tx *solana.Transaction) (solana.Signature, error) {
	return confirm.SendAndConfirmTransaction(
		ctx,
		s.RPCClient,
		s.WSClient,
		tx,
	)
}

// confirmationStatusLevel returns a numeric level for comparison.
// Higher numbers indicate higher confirmation levels.
func confirmationStatusLevel(status rpc.ConfirmationStatusType) int {
	switch status {
	case rpc.ConfirmationStatusProcessed:
		return 1
	case rpc.ConfirmationStatusConfirmed:
		return 2
	case rpc.ConfirmationStatusFinalized:
		return 3
	default:
		return 0
	}
}

// Waits for transaction reaching status
func (s *Solana) WaitForTxStatus(txSig solana.Signature, status rpc.ConfirmationStatusType) error {
	return testutil.WaitForCondition(time.Second*30, time.Second, func() (bool, error) {
		out, err := s.RPCClient.GetSignatureStatuses(context.TODO(), false, txSig)
		if err != nil {
			return false, err
		}

		if out.Value[0].Err != nil {
			return false, fmt.Errorf("transaction %s failed with error: %s", txSig, out.Value[0].Err)
		}

		if confirmationStatusLevel(out.Value[0].ConfirmationStatus) >= confirmationStatusLevel(status) {
			return true, nil
		}
		return false, nil
	})
}

func (s *Solana) FundUser(pubkey solana.PublicKey, amount uint64) (solana.Signature, error) {
	recent, err := s.RPCClient.GetLatestBlockhash(context.TODO(), rpc.CommitmentFinalized)
	if err != nil {
		return solana.Signature{}, err
	}

	tx, err := solana.NewTransaction(
		[]solana.Instruction{
			system.NewTransferInstruction(
				amount,
				s.Faucet.PublicKey(),
				pubkey,
			).Build(),
		},
		recent.Value.Blockhash,
		solana.TransactionPayer(s.Faucet.PublicKey()),
	)
	if err != nil {
		return solana.Signature{}, err
	}

	return s.SignAndBroadcastTxWithConfirmedStatus(context.TODO(), tx, s.Faucet)
}

func (s *Solana) CreateAndFundWallet() (*solana.Wallet, error) {
	wallet := solana.NewWallet()
	if _, err := s.FundUser(wallet.PublicKey(), testvalues.InitialSolBalance); err != nil {
		return nil, err
	}
	return wallet, nil
}

// WaitForProgramAvailability waits for a program to become available with default timeout
// logFn is optional - pass nil to disable logging
func (s *Solana) WaitForProgramAvailability(ctx context.Context, programID solana.PublicKey, logFn func(string, ...interface{})) bool {
	return s.WaitForProgramAvailabilityWithTimeout(ctx, programID, 30, logFn)
}

// WaitForProgramAvailabilityWithTimeout waits for a program to become available with specified timeout
// logFn is optional - pass nil to disable logging
func (s *Solana) WaitForProgramAvailabilityWithTimeout(ctx context.Context, programID solana.PublicKey, timeoutSeconds int, logFn func(string, ...interface{})) bool {
	for i := range timeoutSeconds {
		accountInfo, err := s.RPCClient.GetAccountInfo(ctx, programID)
		if err == nil && accountInfo.Value != nil && accountInfo.Value.Executable {
			if logFn != nil {
				logFn("Program %s is available after %d seconds, owner: %s, executable: %v",
					programID.String(), i+1, accountInfo.Value.Owner.String(), accountInfo.Value.Executable)
			}
			return true
		}
		if i == 0 && logFn != nil {
			logFn("Waiting for program %s to be available...", programID.String())
		}
		time.Sleep(1 * time.Second)
	}
	if logFn != nil {
		logFn("Warning: Program %s still not available after %d seconds", programID.String(), timeoutSeconds)
	}
	return false
}

// SignTx signs a transaction with the provided signers, broadcasts it, and confirms it is finalized, retries with default timeout
func (s *Solana) SignAndBroadcastTxWithRetry(ctx context.Context, tx *solana.Transaction, wallet *solana.Wallet) (solana.Signature, error) {
	return s.SignAndBroadcastTxWithRetryTimeout(ctx, tx, wallet, 30)
}

// SignTx signs a transaction with the provided signers, broadcasts it, and confirms it is finalized, retries with timeout
func (s *Solana) SignAndBroadcastTxWithRetryTimeout(ctx context.Context, tx *solana.Transaction, wallet *solana.Wallet, timeoutSeconds int) (solana.Signature, error) {
	var lastErr error
	for range timeoutSeconds {
		sig, err := s.SignAndBroadcastTx(ctx, tx, wallet)
		if err == nil {
			return sig, nil
		}
		lastErr = err
		time.Sleep(1 * time.Second)
	}
	return solana.Signature{}, fmt.Errorf("transaction broadcast timed out after %d seconds: %w", timeoutSeconds, lastErr)
}

// SignTx signs a transaction with the provided signers, broadcasts it, and confirms it is in confirmed status
func (s *Solana) SignAndBroadcastTxWithConfirmedStatus(ctx context.Context, tx *solana.Transaction, wallet *solana.Wallet) (solana.Signature, error) {
	return s.SignAndBroadcastTxWithOpts(ctx, tx, wallet, rpc.ConfirmationStatusConfirmed)
}

// SignTx signs a transaction with the provided signers, broadcasts it, and confirms it is in requested status
func (s *Solana) SignAndBroadcastTxWithOpts(ctx context.Context, tx *solana.Transaction, wallet *solana.Wallet, status rpc.ConfirmationStatusType) (solana.Signature, error) {
	_, err := s.SignTx(ctx, tx, wallet)
	if err != nil {
		return solana.Signature{}, err
	}

	sig, err := s.RPCClient.SendTransactionWithOpts(
		ctx,
		tx,
		rpc.TransactionOpts{
			SkipPreflight: true,
		},
	)
	if err != nil {
		return solana.Signature{}, err
	}

	err = s.WaitForTxStatus(sig, status)
	if err != nil {
		return solana.Signature{}, err
	}

	return sig, err
}

// WaitForBalanceChange waits for an account balance to change from the initial value
func (s *Solana) WaitForBalanceChange(ctx context.Context, account solana.PublicKey, initialBalance uint64) (uint64, bool) {
	return s.WaitForBalanceChangeWithTimeout(ctx, account, initialBalance, 30)
}

// WaitForBalanceChangeWithTimeout waits for an account balance to change with specified timeout
func (s *Solana) WaitForBalanceChangeWithTimeout(ctx context.Context, account solana.PublicKey, initialBalance uint64, timeoutSeconds int) (uint64, bool) {
	for range timeoutSeconds {
		balanceResp, err := s.RPCClient.GetBalance(ctx, account, rpc.CommitmentConfirmed)
		if err == nil {
			currentBalance := balanceResp.Value
			if currentBalance != initialBalance {
				return currentBalance, true
			}
		}
		time.Sleep(1 * time.Second)
	}
	return initialBalance, false
}

// NewComputeBudgetInstruction creates a SetComputeUnitLimit instruction to increase available compute units
func NewComputeBudgetInstruction(computeUnits uint32) solana.Instruction {
	// Compute Budget Program ID
	computeBudgetProgramID := solana.MustPublicKeyFromBase58("ComputeBudget111111111111111111111111111111")
	data := make([]byte, 5)
	data[0] = 0x02 // SetComputeUnitLimit instruction discriminator
	binary.LittleEndian.PutUint32(data[1:], computeUnits)

	return solana.NewInstruction(
		computeBudgetProgramID,
		solana.AccountMetaSlice{},
		data,
	)
}

// Uint64ToLeBytes converts a uint64 to little-endian bytes
func Uint64ToLeBytes(val uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, val)
	return b
}

// DeployProgram deploys a Solana program using Anchor
// Returns the program ID and any error
func DeployProgram(ctx context.Context, programName, keypairPath, walletPath string, logFn func(string, ...interface{})) (solana.PublicKey, error) {
	programID, _, err := AnchorDeploy(ctx, "programs/solana", programName, keypairPath, walletPath)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("%s program deployment failed: %w", programName, err)
	}
	if logFn != nil {
		logFn("%s program deployed at: %s", programName, programID.String())
	}
	return programID, nil
}

// AccountSet holds the account public keys needed for IBC operations
type AccountSet struct {
	AppState         solana.PublicKey
	RouterState      solana.PublicKey
	IBCApp           solana.PublicKey
	Client           solana.PublicKey
	ClientSequence   solana.PublicKey
	RouterCaller     solana.PublicKey
	PacketCommitment solana.PublicKey
	Escrow           solana.PublicKey
	EscrowState      solana.PublicKey
}

// PrepareBaseAccounts prepares the base account set for IBC operations
func (s *Solana) PrepareBaseAccounts(ctx context.Context, dummyAppProgramID, ics26RouterProgramID solana.PublicKey, port, clientID string) (AccountSet, error) {
	accounts := AccountSet{}
	var err error

	accounts.AppState, _, err = solana.FindProgramAddress([][]byte{[]byte("app_state"), []byte(port)}, dummyAppProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find app_state: %w", err)
	}

	accounts.RouterCaller, _, err = solana.FindProgramAddress([][]byte{[]byte("router_caller")}, dummyAppProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find router_caller: %w", err)
	}

	accounts.RouterState, _, err = solana.FindProgramAddress([][]byte{[]byte("router_state")}, ics26RouterProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find router_state: %w", err)
	}

	accounts.IBCApp, _, err = solana.FindProgramAddress([][]byte{[]byte("ibc_app"), []byte(port)}, ics26RouterProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find ibc_app: %w", err)
	}

	accounts.Client, _, err = solana.FindProgramAddress([][]byte{[]byte("client"), []byte(clientID)}, ics26RouterProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find client: %w", err)
	}

	accounts.ClientSequence, _, err = solana.FindProgramAddress([][]byte{[]byte("client_sequence"), []byte(clientID)}, ics26RouterProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find client_sequence: %w", err)
	}

	clientSequenceAccountInfo, err := s.RPCClient.GetAccountInfo(ctx, accounts.ClientSequence)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to get client_sequence account info: %w", err)
	}

	clientSequenceData, err := ics26_router.ParseAccount_ClientSequence(clientSequenceAccountInfo.Value.Data.GetBinary())
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to parse client_sequence: %w", err)
	}

	nextSequence := clientSequenceData.NextSequenceSend
	sequenceBytes := Uint64ToLeBytes(nextSequence)
	accounts.PacketCommitment, _, err = solana.FindProgramAddress([][]byte{[]byte("packet_commitment"), []byte(clientID), sequenceBytes}, ics26RouterProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find packet_commitment: %w", err)
	}

	return accounts, nil
}

// PrepareTransferAccounts prepares account set including escrow accounts for transfers
func (s *Solana) PrepareTransferAccounts(ctx context.Context, dummyAppProgramID, ics26RouterProgramID solana.PublicKey, port, clientID string) (AccountSet, error) {
	accounts, err := s.PrepareBaseAccounts(ctx, dummyAppProgramID, ics26RouterProgramID, port, clientID)
	if err != nil {
		return AccountSet{}, err
	}

	accounts.Escrow, _, err = solana.FindProgramAddress([][]byte{[]byte("escrow"), []byte(clientID)}, dummyAppProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find escrow: %w", err)
	}

	accounts.EscrowState, _, err = solana.FindProgramAddress([][]byte{[]byte("escrow_state"), []byte(clientID)}, dummyAppProgramID)
	if err != nil {
		return AccountSet{}, fmt.Errorf("failed to find escrow_state: %w", err)
	}

	return accounts, nil
}

// PreparePacketAccounts prepares account set for packet operations (alias for PrepareBaseAccounts)
func (s *Solana) PreparePacketAccounts(ctx context.Context, dummyAppProgramID, ics26RouterProgramID solana.PublicKey, port, clientID string) (AccountSet, error) {
	return s.PrepareBaseAccounts(ctx, dummyAppProgramID, ics26RouterProgramID, port, clientID)
}

// IsPacketCommitmentDeleted checks if a packet commitment has been deleted (account doesn't exist or has 0 lamports)
// Returns true if deleted, false otherwise
func (s *Solana) IsPacketCommitmentDeleted(ctx context.Context, ics26RouterProgramID solana.PublicKey, clientID string, sequence uint64) (bool, error) {
	packetCommitmentPDA, _, err := solana.FindProgramAddress(
		[][]byte{
			[]byte("packet_commitment"),
			[]byte(clientID),
			Uint64ToLeBytes(sequence),
		},
		ics26RouterProgramID,
	)
	if err != nil {
		return false, fmt.Errorf("failed to find packet_commitment PDA: %w", err)
	}

	accountInfo, err := s.RPCClient.GetAccountInfo(ctx, packetCommitmentPDA)
	// Account not found means it was deleted
	if err != nil {
		return true, nil
	}

	// Account exists but has 0 lamports (closed) means it was deleted
	if accountInfo.Value == nil || accountInfo.Value.Lamports == 0 {
		return true, nil
	}

	// Account still exists with balance
	return false, nil
}

// SubmitChunkedUpdateClient submits chunked update client transactions in parallel
// Transaction structure: [chunk1, chunk2, ..., chunkN, assembly]
// logFn is optional - pass nil to disable logging
func (s *Solana) SubmitChunkedUpdateClient(ctx context.Context, resp *relayertypes.UpdateClientResponse, user *solana.Wallet, logFn func(string, ...interface{})) error {
	var batch relayertypes.TransactionBatch
	err := proto.Unmarshal(resp.Tx, &batch)
	if err != nil {
		return fmt.Errorf("failed to unmarshal TransactionBatch: %w", err)
	}
	if len(batch.Txs) == 0 {
		return fmt.Errorf("no chunked transactions provided")
	}

	totalStart := time.Now()
	chunkCount := len(batch.Txs) - 1 // Total minus assembly

	if logFn != nil {
		logFn("=== Starting Chunked Update Client ===")
		logFn("Total transactions: %d (%d chunks + 1 assembly)", len(batch.Txs), chunkCount)
	}

	chunkStart := 0
	chunkEnd := len(batch.Txs) - 1 // Everything except last (assembly)

	type chunkResult struct {
		index    int
		sig      solana.Signature
		err      error
		duration time.Duration
	}

	// Submit chunks in parallel
	if logFn != nil {
		logFn("--- Phase 1: Uploading %d chunks in parallel ---", chunkCount)
	}
	chunksStart := time.Now()
	chunkResults := make(chan chunkResult, chunkEnd-chunkStart)

	for i := chunkStart; i < chunkEnd; i++ {
		go func(idx int) {
			chunkTxStart := time.Now()

			tx, err := solana.TransactionFromDecoder(bin.NewBinDecoder(batch.Txs[idx]))
			if err != nil {
				chunkResults <- chunkResult{
					index:    idx,
					err:      fmt.Errorf("failed to decode chunk %d: %w", idx, err),
					duration: time.Since(chunkTxStart),
				}
				return
			}

			// Sign and broadcast (with processed confirmation for fast feedback)
			sig, err := s.SignAndBroadcastTxWithOpts(ctx, tx, user, rpc.ConfirmationStatusProcessed)
			chunkDuration := time.Since(chunkTxStart)

			if err != nil {
				chunkResults <- chunkResult{
					index:    idx,
					err:      fmt.Errorf("failed to submit chunk %d: %w", idx, err),
					duration: chunkDuration,
				}
				return
			}

			chunkResults <- chunkResult{
				index:    idx,
				sig:      sig,
				duration: chunkDuration,
			}
		}(i)
	}

	// Collect results from all parallel chunk submissions
	completedChunks := 0
	for i := 0; i < chunkEnd-chunkStart; i++ {
		result := <-chunkResults
		if result.err != nil {
			return result.err
		}
		completedChunks++
		if logFn != nil {
			logFn("✓ Chunk %d/%d uploaded in %v - tx: %s", completedChunks, chunkCount, result.duration, result.sig)
		}
	}
	close(chunkResults)

	chunksTotal := time.Since(chunksStart)
	avgChunkTime := chunksTotal / time.Duration(chunkCount)
	if logFn != nil {
		logFn("--- Phase 1 Complete: All %d chunks uploaded in %v (avg: %v/chunk) ---", chunkCount, chunksTotal, avgChunkTime)
	}

	// Submit assembly transaction - must be done last (always the last transaction)
	if logFn != nil {
		logFn("--- Phase 2: Assembling and updating client ---")
	}
	assemblyStart := time.Now()

	tx, err := solana.TransactionFromDecoder(bin.NewBinDecoder(batch.Txs[len(batch.Txs)-1]))
	if err != nil {
		return fmt.Errorf("failed to decode assembly tx: %w", err)
	}

	sig, err := s.SignAndBroadcastTxWithConfirmedStatus(ctx, tx, user)
	if err != nil {
		return fmt.Errorf("failed to submit assembly tx: %w", err)
	}

	assemblyDuration := time.Since(assemblyStart)
	totalDuration := time.Since(totalStart)

	if logFn != nil {
		logFn("✓ Assembly transaction completed in %v - tx: %s", assemblyDuration, sig)
		logFn("=== Chunked Update Client Complete ===")
		logFn("Total time: %v", totalDuration)
		logFn("  - Chunk upload phase: %v (%d chunks in parallel)", chunksTotal, chunkCount)
		logFn("  - Assembly phase: %v", assemblyDuration)
	}

	return nil
}

// SubmitChunkedRelayPackets submits chunked relay packet transactions in parallel
// All packets process in parallel, and within each packet, all chunks submit in parallel
// Returns the signature of the last packet's final transaction
// logFn is optional - pass nil to disable logging
func (s *Solana) SubmitChunkedRelayPackets(ctx context.Context, resp *relayertypes.RelayByTxResponse, user *solana.Wallet, logFn func(string, ...interface{})) (solana.Signature, error) {
	var batch relayertypes.RelayPacketBatch
	err := proto.Unmarshal(resp.Tx, &batch)
	if err != nil {
		return solana.Signature{}, fmt.Errorf("failed to unmarshal RelayPacketBatch: %w", err)
	}
	if len(batch.Packets) == 0 {
		return solana.Signature{}, fmt.Errorf("no relay packets provided")
	}

	totalStart := time.Now()
	if logFn != nil {
		logFn("=== Starting Chunked Relay Packets ===")
		logFn("Total packets: %d", len(batch.Packets))
	}

	totalChunks := 0
	for _, packet := range batch.Packets {
		totalChunks += len(packet.Chunks)
	}
	if logFn != nil {
		logFn("Total chunks across all packets: %d", totalChunks)
	}

	type packetResult struct {
		packetIdx      int
		finalSig       solana.Signature
		err            error
		chunksDuration time.Duration
		finalDuration  time.Duration
		totalDuration  time.Duration
	}

	// Process all packets in parallel
	packetResults := make(chan packetResult, len(batch.Packets))

	for packetIdx, packet := range batch.Packets {
		go func(pktIdx int, pkt *relayertypes.PacketTransactions) {
			packetStart := time.Now()
			if logFn != nil {
				logFn("--- Packet %d: Starting (%d chunks + 1 final tx) ---", pktIdx+1, len(pkt.Chunks))
			}

			type chunkResult struct {
				chunkIdx int
				sig      solana.Signature
				err      error
				duration time.Duration
			}

			// Phase 1: Submit all chunks for this packet in parallel
			chunksStart := time.Now()
			chunkResults := make(chan chunkResult, len(pkt.Chunks))

			for chunkIdx, chunkBytes := range pkt.Chunks {
				go func(chkIdx int, chunkData []byte) {
					chunkStart := time.Now()

					tx, err := solana.TransactionFromDecoder(bin.NewBinDecoder(chunkData))
					if err != nil {
						chunkResults <- chunkResult{
							chunkIdx: chkIdx,
							err:      fmt.Errorf("failed to decode chunk %d: %w", chkIdx, err),
							duration: time.Since(chunkStart),
						}
						return
					}

					// Use processed confirmation for chunks to enable fast parallel submission
					sig, err := s.SignAndBroadcastTxWithOpts(ctx, tx, user, rpc.ConfirmationStatusProcessed)
					chunkDuration := time.Since(chunkStart)

					if err != nil {
						chunkResults <- chunkResult{
							chunkIdx: chkIdx,
							err:      fmt.Errorf("failed to submit chunk %d: %w", chkIdx, err),
							duration: chunkDuration,
						}
						return
					}

					chunkResults <- chunkResult{
						chunkIdx: chkIdx,
						sig:      sig,
						duration: chunkDuration,
					}
				}(chunkIdx, chunkBytes)
			}

			// Collect all chunk results for this packet
			var chunkErr error
			for i := 0; i < len(pkt.Chunks); i++ {
				result := <-chunkResults
				if result.err != nil {
					chunkErr = result.err
					if logFn != nil {
						logFn("✗ Packet %d, Chunk %d failed: %v", pktIdx+1, result.chunkIdx+1, result.err)
					}
				} else if logFn != nil {
					logFn("✓ Packet %d, Chunk %d/%d completed in %v - tx: %s",
						pktIdx+1, result.chunkIdx+1, len(pkt.Chunks), result.duration, result.sig)
				}
			}
			close(chunkResults)
			chunksDuration := time.Since(chunksStart)

			if chunkErr != nil {
				packetResults <- packetResult{
					packetIdx:      pktIdx,
					err:            fmt.Errorf("packet %d chunk upload failed: %w", pktIdx, chunkErr),
					chunksDuration: chunksDuration,
					totalDuration:  time.Since(packetStart),
				}
				return
			}

			if logFn != nil {
				logFn("--- Packet %d: All %d chunks completed in %v, submitting final tx ---",
					pktIdx+1, len(pkt.Chunks), chunksDuration)
			}

			// Phase 2: Submit final transaction for this packet
			finalStart := time.Now()

			finalTx, err := solana.TransactionFromDecoder(bin.NewBinDecoder(pkt.FinalTx))
			if err != nil {
				packetResults <- packetResult{
					packetIdx:      pktIdx,
					err:            fmt.Errorf("packet %d failed to decode final tx: %w", pktIdx, err),
					chunksDuration: chunksDuration,
					finalDuration:  time.Since(finalStart),
					totalDuration:  time.Since(packetStart),
				}
				return
			}

			// Use confirmed confirmation for final tx to ensure chunk data is available
			sig, err := s.SignAndBroadcastTxWithConfirmedStatus(ctx, finalTx, user)
			finalDuration := time.Since(finalStart)
			totalDuration := time.Since(packetStart)

			if err != nil {
				packetResults <- packetResult{
					packetIdx:      pktIdx,
					err:            fmt.Errorf("packet %d failed to submit final tx: %w", pktIdx, err),
					chunksDuration: chunksDuration,
					finalDuration:  finalDuration,
					totalDuration:  totalDuration,
				}
				return
			}

			if logFn != nil {
				logFn("✓ Packet %d: Final tx completed in %v - tx: %s", pktIdx+1, finalDuration, sig)
				logFn("--- Packet %d: Complete in %v (chunks: %v, final: %v) ---",
					pktIdx+1, totalDuration, chunksDuration, finalDuration)
			}

			packetResults <- packetResult{
				packetIdx:      pktIdx,
				finalSig:       sig,
				chunksDuration: chunksDuration,
				finalDuration:  finalDuration,
				totalDuration:  totalDuration,
			}
		}(packetIdx, packet)
	}

	// Collect all packet results
	var lastSig solana.Signature
	var totalChunksDuration time.Duration
	var totalFinalsDuration time.Duration

	for i := 0; i < len(batch.Packets); i++ {
		result := <-packetResults
		if result.err != nil {
			return solana.Signature{}, result.err
		}
		lastSig = result.finalSig
		totalChunksDuration += result.chunksDuration
		totalFinalsDuration += result.finalDuration
	}
	close(packetResults)

	totalDuration := time.Since(totalStart)
	avgChunksDuration := totalChunksDuration / time.Duration(len(batch.Packets))
	avgFinalsDuration := totalFinalsDuration / time.Duration(len(batch.Packets))

	if logFn != nil {
		logFn("=== Chunked Relay Packets Complete ===")
		logFn("Total wall time: %v for %d packets (%d total chunks)", totalDuration, len(batch.Packets), totalChunks)
		logFn("All packets processed in parallel:")
		logFn("  - Avg chunks phase per packet: %v", avgChunksDuration)
		logFn("  - Avg final tx per packet: %v", avgFinalsDuration)
		logFn("Parallelization: All packets + all chunks within each packet submitted concurrently")
	}

	return lastSig, nil
}
