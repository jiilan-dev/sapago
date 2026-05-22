package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	cliName       = "sapago"
	templateURL   = "https://codeberg.org/azzet/azzetbe.git"
	oldModulePath = "codeberg.org/azzet/azzetbe"

	storageMinIO        = "minio"
	storageCloudflareR2 = "cloudflare-r2"
)

var validProjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type newOptions struct {
	ModulePath    string
	Branch        string
	ObjectStorage string
	NoGit         bool
	Force         bool
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "\nerror: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printUsage()
		return nil
	}

	switch args[0] {
	case "new":
		return runNew(args[1:])
	case "version", "--version", "-v":
		fmt.Println(cliName + " dev")
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func runNew(args []string) error {
	flags := flag.NewFlagSet("new", flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	opts := newOptions{}
	flags.StringVar(&opts.ModulePath, "module", "", "Go module path for the new project")
	flags.StringVar(&opts.Branch, "branch", "", "template repository branch/tag to clone")
	flags.StringVar(&opts.ObjectStorage, "storage", "", "object storage provider: minio or cloudflare-r2")
	flags.BoolVar(&opts.NoGit, "no-git", false, "do not initialize a new git repository")
	flags.BoolVar(&opts.Force, "force", false, "create into an existing empty directory")
	if err := flags.Parse(normalizeNewArgs(args)); err != nil {
		printNewUsage()
		return err
	}

	if flags.NArg() != 1 {
		printNewUsage()
		return errors.New("project name is required")
	}

	projectName := strings.TrimSpace(flags.Arg(0))
	if err := validateProjectName(projectName); err != nil {
		return err
	}

	if opts.ModulePath == "" {
		modulePath, err := promptModulePath(projectName)
		if err != nil {
			return err
		}
		opts.ModulePath = modulePath
	}

	if opts.ObjectStorage == "" {
		objectStorage, err := promptObjectStorage()
		if err != nil {
			return err
		}
		opts.ObjectStorage = objectStorage
	} else if err := validateObjectStorage(opts.ObjectStorage); err != nil {
		return err
	}

	targetDir, err := filepath.Abs(projectName)
	if err != nil {
		return fmt.Errorf("resolve target directory: %w", err)
	}

	if err := ensureTargetAvailable(targetDir, opts.Force); err != nil {
		return err
	}
	targetAlreadyExisted := pathExists(targetDir)

	fmt.Printf("Creating Sapago project %q in %s\n", projectName, targetDir)

	if err := cloneTemplate(targetDir, opts.Branch); err != nil {
		if !targetAlreadyExisted {
			_ = removePath(targetDir)
		}
		return err
	}

	if err := removePath(filepath.Join(targetDir, ".git")); err != nil {
		return err
	}

	if err := customizeProject(targetDir, projectName, opts.ModulePath, opts.ObjectStorage); err != nil {
		return err
	}

	if !opts.NoGit {
		if err := initGit(targetDir); err != nil {
			fmt.Printf("warning: failed to initialize git repository: %v\n", err)
		}
	}

	printSuccess(projectName, targetDir)
	return nil
}

func normalizeNewArgs(args []string) []string {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}

		flags = append(flags, arg)
		if flagNeedsValue(arg) && !strings.Contains(arg, "=") && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}

	return append(flags, positionals...)
}

func flagNeedsValue(arg string) bool {
	switch arg {
	case "--module", "-module", "--branch", "-branch", "--storage", "-storage":
		return true
	default:
		return false
	}
}

func printUsage() {
	fmt.Printf(`Sapago CLI

Usage:
  %[1]s new <project-name> [options]
  %[1]s help
  %[1]s version

Examples:
  %[1]s new namaproject
  %[1]s new namaproject --module github.com/you/namaproject
  %[1]s new namaproject --storage minio
  %[1]s new namaproject --branch main --no-git

`, cliName)
}

func printNewUsage() {
	fmt.Printf(`Usage:
  %[1]s new <project-name> [options]

Options:
  --module <path>   Go module path for the new project (if omitted, Sapago will ask)
  --storage <name>  Object storage provider: minio or cloudflare-r2 (if omitted, Sapago will ask)
  --branch <name>   Template repository branch/tag to clone
  --no-git          Do not initialize a new git repository
  --force           Allow installing into an existing empty directory

`, cliName)
}

func validateProjectName(name string) error {
	if name == "" {
		return errors.New("project name cannot be empty")
	}
	if strings.ContainsAny(name, `/\\`) {
		return errors.New("project name must be a directory name, not a path")
	}
	if name == "." || name == ".." {
		return errors.New("project name cannot be . or ..")
	}
	if !validProjectName.MatchString(name) {
		return errors.New("project name may only contain letters, numbers, dots, underscores, and dashes")
	}
	return nil
}

func promptModulePath(defaultModulePath string) (string, error) {
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Printf("Go module path [%s]: ", defaultModulePath)
		answer, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read module path: %w", err)
		}

		modulePath := strings.TrimSpace(answer)
		if modulePath == "" {
			modulePath = defaultModulePath
		}
		if err := validateModulePath(modulePath); err != nil {
			fmt.Printf("Invalid module path: %v\n", err)
			if errors.Is(err, io.EOF) {
				return "", err
			}
			continue
		}
		return modulePath, nil
	}
}

func validateModulePath(modulePath string) error {
	if modulePath == "" {
		return errors.New("module path cannot be empty")
	}
	if strings.ContainsAny(modulePath, " \t\r\n") {
		return errors.New("module path cannot contain whitespace")
	}
	if strings.Contains(modulePath, "\\") {
		return errors.New("module path must use forward slashes, not backslashes")
	}
	return nil
}

func promptObjectStorage() (string, error) {
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Println("Object storage provider:")
		fmt.Println("  1) MinIO (local S3-compatible, good for development)")
		fmt.Println("  2) Cloudflare R2 (production S3-compatible storage)")
		fmt.Print("Choose object storage [1]: ")

		answer, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read object storage choice: %w", err)
		}

		choice := strings.ToLower(strings.TrimSpace(answer))
		switch choice {
		case "", "1", "minio":
			return storageMinIO, nil
		case "2", "r2", "cloudflare", "cloudflare-r2":
			return storageCloudflareR2, nil
		default:
			fmt.Println("Invalid choice. Please choose 1 for MinIO or 2 for Cloudflare R2.")
			if errors.Is(err, io.EOF) {
				return "", errors.New("object storage choice is required")
			}
		}
	}
}

func validateObjectStorage(provider string) error {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case storageMinIO, storageCloudflareR2, "r2", "cloudflare":
		return nil
	default:
		return fmt.Errorf("unsupported object storage provider %q; use minio or cloudflare-r2", provider)
	}
}

func normalizeObjectStorage(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "r2", "cloudflare":
		return storageCloudflareR2
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func ensureTargetAvailable(targetDir string, force bool) error {
	info, err := os.Stat(targetDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect target directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("target path %q already exists and is not a directory", targetDir)
	}
	if !force {
		return fmt.Errorf("target directory %q already exists; use --force only if it is empty", targetDir)
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return fmt.Errorf("read target directory: %w", err)
	}
	if len(entries) > 0 {
		return fmt.Errorf("target directory %q is not empty", targetDir)
	}
	return nil
}

func cloneTemplate(targetDir, branch string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git is required to create a new project")
	}

	args := []string{"clone", "--depth", "1"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, templateURL, targetDir)

	cmd := exec.Command("git", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("clone template repository %s: %w", templateURL, err)
	}
	return nil
}

func customizeProject(root, projectName, modulePath, objectStorage string) error {
	objectStorage = normalizeObjectStorage(objectStorage)

	secret, err := randomHex(32)
	if err != nil {
		return err
	}

	modulePlaceholder := "__SAPAGO_MODULE_PATH_PLACEHOLDER__"
	replacements := []replacement{
		{old: oldModulePath, new: modulePlaceholder},
		{old: "Azzet Backend", new: title(projectName) + " Backend"},
		{old: "Azzet API", new: title(projectName) + " API"},
		{old: "azzetbe", new: projectName},
		{old: "azzet-cvs", new: projectName + "-documents"},
		{old: "Azzet", new: title(projectName)},
		{old: "azzet", new: projectName},
		{old: modulePlaceholder, new: modulePath},
	}

	if err := rewriteTextFiles(root, replacements); err != nil {
		return err
	}

	if err := ensureEnvFile(root, projectName, secret, objectStorage); err != nil {
		return err
	}

	if objectStorage == storageMinIO {
		if err := ensureMinIODockerCompose(root, projectName); err != nil {
			return err
		}
	}

	if err := rewriteGoMod(root, modulePath); err != nil {
		return err
	}

	return nil
}

type replacement struct {
	old string
	new string
}

func rewriteTextFiles(root string, replacements []replacement) error {
	skipDirs := map[string]bool{
		".git": true,
		"bin":  true,
		"dist": true,
	}

	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !isEditableFile(path) {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return nil
		}

		updated := string(data)
		for _, replacement := range replacements {
			updated = strings.ReplaceAll(updated, replacement.old, replacement.new)
		}

		if updated == string(data) {
			return nil
		}
		return os.WriteFile(path, []byte(updated), 0)
	})
}

func isEditableFile(path string) bool {
	switch filepath.Ext(path) {
	case ".go", ".mod", ".sum", ".yaml", ".yml", ".json", ".md", ".toml", ".sql", ".env", ".example", ".gitignore":
		return true
	default:
		return filepath.Base(path) == "Makefile"
	}
}

func ensureEnvFile(root, projectName, secret, objectStorage string) error {
	envPath := filepath.Join(root, ".env")
	if _, err := os.Stat(envPath); err == nil {
		return replaceEnvValues(envPath, projectName, secret, objectStorage)
	}

	examplePath := filepath.Join(root, ".env.example")
	if _, err := os.Stat(examplePath); err == nil {
		if err := copyFile(examplePath, envPath); err != nil {
			return err
		}
		return replaceEnvValues(envPath, projectName, secret, objectStorage)
	}

	content := fmt.Sprintf(`APP_ENV=development
APP_PORT=8080
APP_SECRET=%s
DATABASE_URL=postgres://%s:%s123@localhost:5432/%s?sslmode=disable
REDIS_URL=redis://localhost:6379
`, secret, projectName, projectName, projectName)
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		return err
	}
	return replaceEnvValues(envPath, projectName, secret, objectStorage)
}

func replaceEnvValues(path, projectName, secret, objectStorage string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	values := storageEnvValues(projectName, objectStorage)
	values["APP_ENV"] = "development"
	values["APP_SECRET"] = secret
	values["DATABASE_URL"] = fmt.Sprintf("postgres://%s:%s123@localhost:5432/%s?sslmode=disable", projectName, projectName, projectName)
	values["REDIS_URL"] = "redis://localhost:6379"
	values["SMTP_FROM"] = "noreply@" + projectName + ".local"

	lines := strings.Split(string(data), "\n")
	seen := map[string]bool{}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || !strings.Contains(trimmed, "=") {
			continue
		}
		key := strings.TrimSpace(strings.SplitN(trimmed, "=", 2)[0])
		if value, ok := values[key]; ok {
			lines[i] = key + "=" + value
			seen[key] = true
		}
	}

	for key, value := range values {
		if !seen[key] {
			lines = append(lines, key+"="+value)
		}
	}

	return os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600)
}

func storageEnvValues(projectName, objectStorage string) map[string]string {
	bucketName := projectName + "-documents"

	values := map[string]string{
		"OBJECT_STORAGE_PROVIDER": objectStorage,
		"R2_BUCKET_NAME":          bucketName,
	}

	switch objectStorage {
	case storageMinIO:
		values["R2_ACCOUNT_ID"] = ""
		values["R2_ACCESS_KEY_ID"] = "minioadmin"
		values["R2_SECRET_ACCESS_KEY"] = "minioadmin"
		values["R2_ENDPOINT"] = "http://localhost:9000"
		values["MINIO_ROOT_USER"] = "minioadmin"
		values["MINIO_ROOT_PASSWORD"] = "minioadmin"
		values["MINIO_BUCKET_NAME"] = bucketName
		values["MINIO_ENDPOINT"] = "http://localhost:9000"
	case storageCloudflareR2:
		values["R2_ACCOUNT_ID"] = "your-account-id"
		values["R2_ACCESS_KEY_ID"] = "your-access-key"
		values["R2_SECRET_ACCESS_KEY"] = "your-secret-key"
		values["R2_ENDPOINT"] = "https://your-account.r2.cloudflarestorage.com"
	}

	return values
}

func ensureMinIODockerCompose(root, projectName string) error {
	composePath := filepath.Join(root, "docker-compose.yml")
	data, err := os.ReadFile(composePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	content := string(data)
	if strings.Contains(content, "container_name: "+projectName+"-minio") || strings.Contains(content, "image: minio/minio") {
		return nil
	}

	minioService := fmt.Sprintf(`
  # MinIO - Local S3-compatible object storage
  minio:
    image: minio/minio:latest
    container_name: %[1]s-minio
    command: server /data --console-address ":9001"
    environment:
      MINIO_ROOT_USER: minioadmin
      MINIO_ROOT_PASSWORD: minioadmin
    ports:
      - "9000:9000"  # S3 API
      - "9001:9001"  # Web console
    volumes:
      - minio_data:/data
    healthcheck:
      test: ["CMD", "mc", "ready", "local"]
      interval: 10s
      timeout: 5s
      retries: 5
    networks:
      - %[1]s-network
`, projectName)

	volumesIndex := strings.Index(content, "\nvolumes:")
	if volumesIndex == -1 {
		content += minioService + "\nvolumes:\n  minio_data:\n"
	} else {
		content = content[:volumesIndex] + minioService + content[volumesIndex:]
		if !strings.Contains(content, "\n  minio_data:") {
			content = strings.Replace(content, "\nnetworks:\n", "  minio_data:\n\nnetworks:\n", 1)
		}
	}

	return os.WriteFile(composePath, []byte(content), 0o644)
}

func rewriteGoMod(root, modulePath string) error {
	goModPath := filepath.Join(root, "go.mod")
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "module ") {
		return errors.New("go.mod does not start with a module declaration")
	}
	lines[0] = "module " + modulePath
	return os.WriteFile(goModPath, []byte(strings.Join(lines, "\n")), 0o644)
}

func initGit(root string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return err
	}

	commands := [][]string{
		{"init"},
		{"add", "."},
		{"commit", "-m", "Initial commit"},
	}
	for _, args := range commands {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil {
			return err
		}
	}
	return nil
}

func randomHex(bytesCount int) (string, error) {
	b := make([]byte, bytesCount)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate app secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func removePath(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}

func title(value string) string {
	value = strings.ReplaceAll(value, "-", " ")
	value = strings.ReplaceAll(value, "_", " ")
	words := strings.Fields(value)
	for i, word := range words {
		if word == "" {
			continue
		}
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	if len(words) == 0 {
		return value
	}
	return strings.Join(words, " ")
}

func printSuccess(projectName, targetDir string) {
	fmt.Printf(`
Project %q is ready.

Next steps:
  cd %s
  cp .env.example .env   # optional, .env is already generated when possible
  docker compose up -d
  go mod tidy
  make run-api

`, projectName, targetDir)
}

func askYesNo(question string) bool {
	fmt.Printf("%s [y/N]: ", question)
	reader := bufio.NewReader(os.Stdin)
	answer, _ := reader.ReadString('\n')
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}
