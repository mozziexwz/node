package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/mozziexwz/node/internal/agentupdater"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "keygen":
		runKeygen()
	case "sign":
		runSign(os.Args[2:])
	case "verify":
		runVerify(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage:")
	fmt.Fprintln(os.Stderr, "  release-sign keygen")
	fmt.Fprintln(os.Stderr, "  MSBOOST_RELEASE_SIGNING_KEY=<64-hex-seed> release-sign sign --version vX.Y.Z --sums SHA256SUMS --out SHA256SUMS.sig")
	fmt.Fprintln(os.Stderr, "  release-sign verify --version vX.Y.Z --sums SHA256SUMS --sig SHA256SUMS.sig [--pubkey <64-hex>]")
}

func runKeygen() {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("PUBLIC_KEY_HEX=%s\n", hex.EncodeToString(pub))
	fmt.Printf("SIGNING_SEED_HEX=%s\n", hex.EncodeToString(priv.Seed()))
	fmt.Fprintln(os.Stderr, "请将 SIGNING_SEED_HEX 保存至 GitHub Actions Secret: MSBOOST_RELEASE_SIGNING_KEY（切勿提交进代码库，并离线妥善备份）。")
	fmt.Fprintln(os.Stderr, "请将 PUBLIC_KEY_HEX 写入 internal/agentupdater/verify.go 的 releasePublicKeysHex。")
}

func runSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	version := fs.String("version", "", "Release tag vX.Y.Z")
	sumsPath := fs.String("sums", "", "Path to SHA256SUMS")
	outPath := fs.String("out", "", "Output path for SHA256SUMS.sig")
	_ = fs.Parse(args)
	if *version == "" || *sumsPath == "" || *outPath == "" {
		log.Fatal("sign requires --version, --sums, and --out")
	}
	seedHex := strings.TrimSpace(os.Getenv("MSBOOST_RELEASE_SIGNING_KEY"))
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		log.Fatal("MSBOOST_RELEASE_SIGNING_KEY must be a 64-character hex Ed25519 seed")
	}
	sumsRaw, err := os.ReadFile(*sumsPath)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := agentupdater.ParseSHA256SUMS(sumsRaw); err != nil {
		log.Fatalf("invalid SHA256SUMS: %v", err)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	sigRaw, err := agentupdater.SignRelease(priv, *version, sumsRaw)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*outPath, sigRaw, 0644); err != nil {
		log.Fatal(err)
	}
}

func runVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	version := fs.String("version", "", "Release tag vX.Y.Z")
	sumsPath := fs.String("sums", "", "Path to SHA256SUMS")
	sigPath := fs.String("sig", "", "Path to SHA256SUMS.sig")
	pubkeyHex := fs.String("pubkey", "", "Optional comma-separated 64-hex public key(s); defaults to compiled-in keys")
	_ = fs.Parse(args)
	if *version == "" || *sumsPath == "" || *sigPath == "" {
		log.Fatal("verify requires --version, --sums, and --sig")
	}
	var keys []ed25519.PublicKey
	var err error
	if strings.TrimSpace(*pubkeyHex) != "" {
		keys, err = agentupdater.ParsePublicKeysHex(*pubkeyHex)
	} else {
		keys, err = agentupdater.ReleasePublicKeys()
	}
	if err != nil {
		log.Fatal(err)
	}
	sumsRaw, err := os.ReadFile(*sumsPath)
	if err != nil {
		log.Fatal(err)
	}
	sigRaw, err := os.ReadFile(*sigPath)
	if err != nil {
		log.Fatal(err)
	}
	if err := agentupdater.VerifyReleaseSignature(keys, *version, sumsRaw, sigRaw); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("OK: verified Ed25519 signature for %s\n", *version)
}
