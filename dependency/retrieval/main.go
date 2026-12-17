package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/paketo-buildpacks/libdependency/retrieve"
	"github.com/paketo-buildpacks/libdependency/upstream"
	"github.com/paketo-buildpacks/libdependency/versionology"
	"github.com/paketo-buildpacks/packit/v2/cargo"
)

type PhpMetadata struct {
	SemverVersion *semver.Version
}

func (phpMetadata PhpMetadata) Version() *semver.Version {
	return phpMetadata.SemverVersion
}

type PhpSource struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
	MD5      string `json:"md5"`
}

type PhpRelease struct {
	Version string
	Date    *time.Time
	Source  []PhpSource
}

type PhpRawRelease struct {
	Date   string      `json:"date"`
	Source []PhpSource `json:"source"`
	Museum bool        `json:"museum"`
}

type StackAndTargetPair struct {
	stacks []string
	target string
}

type PlatformStackTarget struct {
	stacks []string
	target string
	os     string
	arch   string
}

var supportedStacks = []StackAndTargetPair{
	{stacks: []string{"io.buildpacks.stacks.jammy"}, target: "jammy"},
	{stacks: []string{"io.buildpacks.stacks.noble"}, target: "noble"},
	{stacks: []string{"io.buildpacks.stacks.resolute"}, target: "resolute"},
}

var supportedPlatforms = map[string][]string{
	"linux": {"amd64", "arm64"},
}

const phpReleasesBaseURL = "https://raw.githubusercontent.com/paketo-buildpacks/php-dist/main/php-releases"
const phpNetReleasesURL = "https://www.php.net/releases/index.php?json"

func getSupportedPlatformStackTargets() []PlatformStackTarget {
	var platformStackTargets []PlatformStackTarget

	for os, architectures := range supportedPlatforms {
		for _, arch := range architectures {
			for _, pair := range supportedStacks {
				platformStackTargets = append(platformStackTargets, PlatformStackTarget{
					stacks: pair.stacks,
					target: pair.target,
					os:     os,
					arch:   arch,
				})
			}
		}
	}

	return platformStackTargets
}

func main() {
	if err := maybeRefreshLocalPHPReleases(); err != nil {
		fmt.Fprintf(os.Stderr, "could not refresh local php releases metadata: %s\n", err)
		os.Exit(1)
	}

	retrieve.NewMetadata("php", getAllVersions, generateMetadata)
}

func maybeRefreshLocalPHPReleases() error {
	if !strings.EqualFold(os.Getenv("PHP_RELEASES_REFRESH"), "true") {
		return nil
	}

	localDir := os.Getenv("PHP_RELEASES_DIR")
	if localDir == "" {
		localDir = filepath.FromSlash("../../php-releases")
	}

	if err := os.MkdirAll(localDir, os.ModePerm); err != nil {
		return fmt.Errorf("could not create php releases directory %s: %w", localDir, err)
	}

	// php.net's CDN caches each URL for up to 30 days and would hide releases
	// published since then, so make the URLs unique.
	cacheBuster := fmt.Sprintf("&t=%d", time.Now().Unix())

	webClient := NewWebClient()
	releasesURL := phpNetReleasesURL + cacheBuster
	body, err := webClient.Get(releasesURL)
	if err != nil {
		return fmt.Errorf("could not fetch %s: %w", releasesURL, err)
	}

	if err := os.WriteFile(filepath.Join(localDir, "releases.json"), body, 0644); err != nil {
		return fmt.Errorf("could not write releases.json: %w", err)
	}

	var phpLines map[string]interface{}
	if err := json.Unmarshal(body, &phpLines); err != nil {
		return fmt.Errorf("could not unmarshal releases.json: %w", err)
	}

	for line := range phpLines {
		lineURL := fmt.Sprintf("%s&version=%s&max=1000%s", phpNetReleasesURL, url.QueryEscape(line), cacheBuster)
		lineBody, err := webClient.Get(lineURL)
		if err != nil {
			return fmt.Errorf("could not fetch %s: %w", lineURL, err)
		}

		fileName := filepath.Join(localDir, fmt.Sprintf("php-%s.json", line))
		if err := os.WriteFile(fileName, lineBody, 0644); err != nil {
			return fmt.Errorf("could not write %s: %w", fileName, err)
		}
	}

	return nil
}

func getAllVersions() (versionology.VersionFetcherArray, error) {
	phpReleases, err := getPhpReleases()
	if err != nil {
		return nil, err
	}

	sort.Slice(phpReleases, func(i, j int) bool {
		if phpReleases[i].Date.Equal(*phpReleases[j].Date) {
			return phpReleases[i].Version > phpReleases[j].Version
		}
		return phpReleases[i].Date.After(*phpReleases[j].Date)
	})

	var versions []versionology.VersionFetcher
	for _, release := range phpReleases {
		versions = append(versions, PhpMetadata{
			semver.MustParse(release.Version),
		})
	}

	return versions, nil
}

func generateMetadata(versionFetcher versionology.VersionFetcher) ([]versionology.Dependency, error) {
	version := versionFetcher.Version().String()

	release, err := getRelease(version)
	if err != nil {
		return nil, fmt.Errorf("could not get release: %w", err)
	}

	dependencyURL := dependencyURL(release, version)
	dependencySHA, err := getDependencySHA(release, version)
	if err != nil {
		return nil, err
	}

	// // releaseDate is the patch releaseDate
	// releaseDate, err := getReleaseDate(release)
	// if err != nil {
	// 	return nil, fmt.Errorf("could not get release date: %w", err)
	// }

	// deprecationDate is the minor version line deprecation date
	deprecationDate, err := getDeprecationDate(version)
	if err != nil {
		return nil, fmt.Errorf("could not get version line deprecation date: %w", err)
	}

	cpe := fmt.Sprintf("cpe:2.3:a:php:php:%s:*:*:*:*:*:*:*", version)
	purl := retrieve.GeneratePURL("php", version, dependencySHA, dependencyURL)

	platformStackTargets := getSupportedPlatformStackTargets()

	var dependencies []versionology.Dependency

	for _, platformTarget := range platformStackTargets {
		fmt.Printf("Generating metadata for %s %s %s %s\n", platformTarget.os, platformTarget.arch, platformTarget.target, version)

		dep := cargo.ConfigMetadataDependency{
			Arch:            platformTarget.arch,
			CPE:             cpe,
			DeprecationDate: deprecationDate,
			ID:              "php",
			Licenses:        retrieve.LookupLicenses(dependencyURL, upstream.DefaultDecompress),
			Name:            "PHP",
			OS:              platformTarget.os,
			PURL:            purl,
			Source:          dependencyURL,
			SourceChecksum:  fmt.Sprintf("sha256:%s", dependencySHA),
			Stacks:          platformTarget.stacks,
			Version:         version,
		}

		dependency, err := versionology.NewDependency(dep, platformTarget.target)
		if err != nil {
			return nil, fmt.Errorf("could not create %s dependency: %w", platformTarget.target, err)
		}
		dependencies = append(dependencies, dependency)
	}

	return dependencies, nil
}

func getPhpReleases() ([]PhpRelease, error) {
	body, err := getPHPReleasesJSON(
		"releases.json",
		fmt.Sprintf("%s/releases.json", phpReleasesBaseURL),
	)
	if err != nil {
		return nil, fmt.Errorf("could not hit php.net: %w", err)
	}

	var phpLines map[string]interface{}
	err = json.Unmarshal(body, &phpLines)
	if err != nil {
		return nil, fmt.Errorf("could not unmarshal version lines response: %w\n%s", err, body)
	}

	var versionLines []string
	for line := range phpLines {
		if line == "3" {
			continue
		}

		versionLines = append(versionLines, line)
	}
	sort.Strings(versionLines)

	var allPhpReleases []PhpRelease

	for _, line := range versionLines {
		body, err = getPHPReleasesJSON(
			fmt.Sprintf("php-%s.json", line),
			fmt.Sprintf("%s/php-%s.json", phpReleasesBaseURL, line),
		)
		if err != nil {
			return nil, fmt.Errorf("could not hit php.net: %w", err)
		}

		var phpRawReleases map[string]PhpRawRelease
		err = json.Unmarshal(body, &phpRawReleases)
		if err != nil {
			return nil, fmt.Errorf("could not unmarshal version lines response: %w\n%s", err, body)
		}

		for version, release := range phpRawReleases {
			releaseDate, err := parseReleaseDate(release.Date)
			if err != nil {
				return nil, fmt.Errorf("could not parse release date: %w", err)
			}

			allPhpReleases = append(allPhpReleases, PhpRelease{
				Version: version,
				Date:    releaseDate,
				Source:  release.Source,
			})
		}
	}

	return allPhpReleases, nil
}

func parseReleaseDate(date string) (*time.Time, error) {
	if parsedDate, err := time.Parse("02 Jan 2006", date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("2 Jan 2006", date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("02 January 2006", date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("2 January 2006", date); err == nil {
		return &parsedDate, nil
	}

	return nil, fmt.Errorf("release date '%s' did not match any expected patterns", date)
}

func getRelease(version string) (PhpRawRelease, error) {
	semverSplit := strings.Split(version, ".")

	searchMajorVersion := semverSplit[0]
	patchVersion := semverSplit[2]

	// Mirroring what PHP does, it converts the wildcard patch version to the oldest patch version for that line.
	// Eg:  7.4.x ---- 7.4.0
	// Note: Assuming that the oldest patch version is always 0.
	if patchVersion == "*" {
		// Note: 8.4.0 is missing in the information from php.net
		if version == "8.4.*" {
			version = strings.ReplaceAll(version, "*", "1")
		} else {
			version = strings.ReplaceAll(version, "*", "0")
		}
	}

	body, err := getPHPReleasesJSON(
		fmt.Sprintf("php-%s.json", searchMajorVersion),
		fmt.Sprintf("%s/php-%s.json", phpReleasesBaseURL, searchMajorVersion),
	)
	if err != nil {
		return PhpRawRelease{}, fmt.Errorf("could not hit php.net: %w", err)
	}

	var phpRawReleases map[string]PhpRawRelease
	err = json.Unmarshal(body, &phpRawReleases)
	if err != nil {
		return PhpRawRelease{}, fmt.Errorf("could not unmarshal version lines response: %w\n%s", err, body)
	}

	for rawPhpVersion, release := range phpRawReleases {
		if rawPhpVersion == version {
			return release, nil
		}
	}

	return PhpRawRelease{}, nil
}

func getPHPReleasesJSON(fileName, remoteURL string) ([]byte, error) {
	localPath := phpReleasesLocalPath(fileName)
	if localPath != "" {
		body, err := os.ReadFile(localPath)
		if err == nil {
			return body, nil
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("could not read local php releases file %s: %w", localPath, err)
		}
	}

	webClient := NewWebClient()
	body, err := webClient.Get(remoteURL)
	if err != nil {
		return nil, err
	}

	return body, nil
}

func phpReleasesLocalPath(fileName string) string {
	if dir := os.Getenv("PHP_RELEASES_DIR"); dir != "" {
		return filepath.Join(dir, fileName)
	}

	if _, err := os.Stat(filepath.FromSlash("../../php-releases")); err == nil {
		return filepath.Join(filepath.FromSlash("../../php-releases"), fileName)
	}

	return ""
}

func dependencyURL(release PhpRawRelease, version string) string {
	if release.Museum {
		majorVersion := version[0:1]
		return fmt.Sprintf("https://museum.php.net/php%s/php-%s.tar.gz", majorVersion, version)
	}

	return fmt.Sprintf("https://github.com/php/web-php-distributions/raw/master/php-%s.tar.gz", version)
}

func getDependencySHA(release PhpRawRelease, version string) (string, error) {
	for _, file := range release.Source {
		if filepath.Ext(file.Filename) == ".gz" {
			if file.SHA256 != "" {
				return file.SHA256, nil
			} else if file.MD5 != "" || dependencyVersionIsMissingChecksum(version) {
				sha, err := getSHA256FromReleaseFile(release, file, version)
				if err != nil {
					return "", fmt.Errorf("could not get SHA256 from release file: %w", err)
				}

				return sha, nil
			} else {
				return "", fmt.Errorf("could not find SHA256 or MD5 for %s", version)
			}
		}
	}

	return "", fmt.Errorf("could not find .tar.gz file for %s", version)
}

func dependencyVersionIsMissingChecksum(version string) bool {
	versionsWithMissingChecksum := map[string]bool{
		"5.1.6":  true,
		"5.1.5":  true,
		"5.1.4":  true,
		"5.1.3":  true,
		"5.1.2":  true,
		"5.1.1":  true,
		"5.1.0":  true,
		"5.0.5":  true,
		"5.0.4":  true,
		"5.0.3":  true,
		"5.0.2":  true,
		"5.0.1":  true,
		"5.0.0":  true,
		"4.4.5":  true,
		"4.4.4":  true,
		"4.4.3":  true,
		"4.4.2":  true,
		"4.4.1":  true,
		"4.4.0":  true,
		"4.3.11": true,
		"4.3.10": true,
		"4.3.9":  true,
		"4.3.8":  true,
		"4.3.7":  true,
		"4.3.6":  true,
		"4.3.5":  true,
		"4.3.4":  true,
		"4.3.3":  true,
		"4.3.2":  true,
		"4.3.1":  true,
		"4.3.0":  true,
		"4.2.3":  true,
		"4.2.2":  true,
		"4.2.1":  true,
		"4.2.0":  true,
		"4.1.2":  true,
		"4.1.1":  true,
		"4.1.0":  true,
		"4.0.6":  true,
		"4.0.5":  true,
		"4.0.4":  true,
		"4.0.3":  true,
		"4.0.2":  true,
		"4.0.1":  true,
		"4.0.0":  true,
	}

	_, shouldBeIgnored := versionsWithMissingChecksum[version]
	return shouldBeIgnored
}

func getSHA256FromReleaseFile(release PhpRawRelease, file PhpSource, version string) (string, error) {
	webClient := NewWebClient()
	tempDir, err := os.MkdirTemp("", "php")
	if err != nil {
		return "", fmt.Errorf("could not create temp directory: %w", err)
	}
	defer os.RemoveAll(tempDir)

	dependencyOutputPath := filepath.Join(tempDir, file.Filename)
	err = webClient.Download(dependencyURL(release, version), dependencyOutputPath)
	if err != nil {
		return "", fmt.Errorf("could not download dependency: %w", err)
	}

	if !dependencyVersionHasIncorrectChecksum(version) && file.MD5 != "" {
		err = verifyMD5(dependencyOutputPath, file.MD5)
		if err != nil {
			return "", fmt.Errorf("dependency signature verification failed: %w", err)
		}
	}

	sha256, err := getSHA256(dependencyOutputPath)
	if err != nil {
		return "", fmt.Errorf("could not get SHA256: %w", err)
	}

	return sha256, nil
}

func dependencyVersionHasIncorrectChecksum(version string) bool {
	versionsWithWrongChecksum := map[string]bool{
		"5.3.25": true,
		"5.3.11": true,
		"5.2.14": true,
	}

	_, shouldBeIgnored := versionsWithWrongChecksum[version]
	return shouldBeIgnored
}

func getMD5(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "nil", fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	hash := md5.New()
	_, err = io.Copy(hash, file)
	if err != nil {
		return "nil", fmt.Errorf("failed to calculate MD5: %w", err)
	}

	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func verifyMD5(path, expectedMD5 string) error {
	actualMD5, err := getMD5(path)
	if err != nil {
		return fmt.Errorf("failed to get actual MD5: %w", err)
	}

	if actualMD5 != expectedMD5 {
		return fmt.Errorf("expected MD5 '%s' but got '%s'", expectedMD5, actualMD5)
	}

	return nil
}

func getSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "nil", fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err != nil {
		return "nil", fmt.Errorf("failed to calculate SHA256: %w", err)
	}

	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func getReleaseDate(release PhpRawRelease) (*time.Time, error) {
	if parsedDate, err := time.Parse("02 Jan 2006", release.Date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("2 Jan 2006", release.Date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("02 January 2006", release.Date); err == nil {
		return &parsedDate, nil
	}

	if parsedDate, err := time.Parse("2 January 2006", release.Date); err == nil {
		return &parsedDate, nil
	}

	return nil, fmt.Errorf("release date '%s' did not match any expected patterns", release.Date)
}

func getDeprecationDate(version string) (*time.Time, error) {
	semVer, err := semver.NewVersion(version)
	if err != nil {
		return nil, fmt.Errorf("could not calculate minor version line for %s: %w", version, err)
	}

	versionLine := fmt.Sprintf("%d.%d.*", semVer.Major(), semVer.Minor())
	release, err := getRelease(versionLine)
	if err != nil {
		return nil, fmt.Errorf("could not get version-line release: %w", err)
	}
	versionLineReleaseDate, err := getReleaseDate(release)
	if err != nil {
		return nil, fmt.Errorf("could not get version-line release: %w", err)
	}
	return calculateDeprecationDate(*versionLineReleaseDate), nil
}

func calculateDeprecationDate(releaseDate time.Time) *time.Time {
	deprecationDate := time.Date(releaseDate.Year()+3, releaseDate.Month(), releaseDate.Day(),
		0, 0, 0, 0, time.UTC)

	return &deprecationDate
}
