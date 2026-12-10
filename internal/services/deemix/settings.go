package deemix

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/drevilish/playlist-lab/internal/db"
)

// TagSettings mirrors deemix-gui's settings.js DEFAULTS.tags - which ID3/
// Vorbis-comment fields get written into a downloaded file. Field names
// match the original JS keys so anyone who used deemix-gui recognizes them.
type TagSettings struct {
	Title                bool   `json:"title"`
	Artist               bool   `json:"artist"`
	Artists              bool   `json:"artists"`
	Album                bool   `json:"album"`
	Cover                bool   `json:"cover"`
	TrackNumber          bool   `json:"trackNumber"`
	TrackTotal           bool   `json:"trackTotal"`
	DiscNumber           bool   `json:"discNumber"`
	DiscTotal            bool   `json:"discTotal"`
	AlbumArtist          bool   `json:"albumArtist"`
	Genre                bool   `json:"genre"`
	Year                 bool   `json:"year"`
	Date                 bool   `json:"date"`
	Explicit             bool   `json:"explicit"`
	ISRC                 bool   `json:"isrc"`
	Length               bool   `json:"length"`
	Barcode              bool   `json:"barcode"`
	BPM                  bool   `json:"bpm"`
	ReplayGain           bool   `json:"replayGain"`
	Label                bool   `json:"label"`
	Lyrics               bool   `json:"lyrics"`
	Copyright            bool   `json:"copyright"`
	Composer             bool   `json:"composer"`
	InvolvedPeople       bool   `json:"involvedPeople"`
	Source               bool   `json:"source"`
	Rating               bool   `json:"rating"`
	SaveID3v1            bool   `json:"saveID3v1"`
	MultiArtistSeparator string `json:"multiArtistSeparator"` // "default" | "nothing" | any literal separator string
	CoverDescriptionUTF8 bool   `json:"coverDescriptionUTF8"`
}

// Settings controls download paths, quality, artwork, and tags.
type Settings struct {
	DownloadLocation         string      `json:"downloadLocation"`
	TracknameTemplate        string      `json:"tracknameTemplate"`
	AlbumTracknameTemplate   string      `json:"albumTracknameTemplate"`
	CreateArtistFolder       bool        `json:"createArtistFolder"`
	ArtistNameTemplate       string      `json:"artistNameTemplate"`
	CreateAlbumFolder        bool        `json:"createAlbumFolder"`
	AlbumNameTemplate        string      `json:"albumNameTemplate"`
	CreateCDFolder           bool        `json:"createCDFolder"`
	CreateSingleFolder       bool        `json:"createSingleFolder"`
	PadTracks                bool        `json:"padTracks"`
	PaddingSize              string      `json:"paddingSize"`
	IllegalCharacterReplacer string      `json:"illegalCharacterReplacer"`
	QueueConcurrency         int         `json:"queueConcurrency"`
	MaxBitrate               string      `json:"maxBitrate"` // TrackFormats: "9"=FLAC "3"=MP3_320 "1"=MP3_128
	FallbackBitrate          bool        `json:"fallbackBitrate"`
	LogErrors                bool        `json:"logErrors"`
	LogSearched              bool        `json:"logSearched"`
	OverwriteFile            string      `json:"overwriteFile"` // "y"|"n"|"e"|"b"|"t" - see OverwriteOption consts
	EmbeddedArtworkSize      int         `json:"embeddedArtworkSize"`
	EmbeddedArtworkPNG       bool        `json:"embeddedArtworkPNG"`
	LocalArtworkSize         int         `json:"localArtworkSize"`
	LocalArtworkFormat       string      `json:"localArtworkFormat"`
	SaveArtwork              bool        `json:"saveArtwork"`
	CoverImageTemplate       string      `json:"coverImageTemplate"`
	SaveArtworkArtist        bool        `json:"saveArtworkArtist"`
	ArtistImageTemplate      string      `json:"artistImageTemplate"`
	JpegImageQuality         int         `json:"jpegImageQuality"`
	DateFormat               string      `json:"dateFormat"`
	RemoveAlbumVersion       bool        `json:"removeAlbumVersion"`
	RemoveDuplicateArtists   bool        `json:"removeDuplicateArtists"`
	FeaturedToTitle          string      `json:"featuredToTitle"` // "0"|"1"|"2"|"3" - see FeaturesOption consts
	TitleCasing              string      `json:"titleCasing"`
	ArtistCasing             string      `json:"artistCasing"`
	ExecuteCommand           string      `json:"executeCommand"`
	FolderPermissions        string      `json:"folderPermissions"`
	FilePermissions          string      `json:"filePermissions"`
	Tags                     TagSettings `json:"tags"`
}

// Overwrite options, mirroring deemix-gui's settings.js OverwriteOption.
const (
	OverwriteYes          = "y"
	OverwriteNo           = "n"
	OverwriteDontCheckExt = "e"
	OverwriteKeepBoth     = "b"
	OverwriteOnlyTags     = "t"
)

// Featured-artist title options, mirroring settings.js FeaturesOption.
const (
	FeaturesNoChange         = "0"
	FeaturesRemoveTitle      = "1"
	FeaturesMoveTitle        = "2"
	FeaturesRemoveTitleAlbum = "3"
)

// Bitrate values, mirroring deezer-js's TrackFormats.
const (
	BitrateFLAC    = "9"
	BitrateMP3_320 = "3"
	BitrateMP3_128 = "1"
)

// DefaultSettings mirrors settings.js's DEFAULTS - used whenever no admin
// config row exists yet (first run) or a saved blob fails to parse.
func DefaultSettings() Settings {
	return Settings{
		DownloadLocation:         "/downloads",
		TracknameTemplate:        "%artist% - %title%",
		AlbumTracknameTemplate:   "%tracknumber% - %title%",
		CreateArtistFolder:       false,
		ArtistNameTemplate:       "%artist%",
		CreateAlbumFolder:        true,
		AlbumNameTemplate:        "%artist% - %album%",
		CreateCDFolder:           true,
		CreateSingleFolder:       false,
		PadTracks:                true,
		PaddingSize:              "0",
		IllegalCharacterReplacer: "_",
		QueueConcurrency:         3,
		MaxBitrate:               BitrateMP3_320,
		FallbackBitrate:          false,
		LogErrors:                true,
		LogSearched:              false,
		OverwriteFile:            OverwriteNo,
		EmbeddedArtworkSize:      800,
		EmbeddedArtworkPNG:       false,
		LocalArtworkSize:         1200,
		LocalArtworkFormat:       "jpg",
		SaveArtwork:              true,
		CoverImageTemplate:       "cover",
		SaveArtworkArtist:        false,
		ArtistImageTemplate:      "folder",
		JpegImageQuality:         90,
		DateFormat:               "Y-M-D",
		RemoveAlbumVersion:       false,
		RemoveDuplicateArtists:   true,
		FeaturedToTitle:          FeaturesNoChange,
		TitleCasing:              "nothing",
		ArtistCasing:             "nothing",
		ExecuteCommand:           "",
		FolderPermissions:        "0755",
		FilePermissions:          "0644",
		Tags: TagSettings{
			Title: true, Artist: true, Artists: true, Album: true, Cover: true,
			TrackNumber: true, TrackTotal: false, DiscNumber: true, DiscTotal: false,
			AlbumArtist: true, Genre: true, Year: true, Date: true, Explicit: false,
			ISRC: true, Length: true, Barcode: true, BPM: true, ReplayGain: false,
			Label: true, Lyrics: false, Copyright: false,
			Composer: false, InvolvedPeople: false, Source: false, Rating: false,
			MultiArtistSeparator: "default",
			CoverDescriptionUTF8: false,
		},
	}
}

const adminConfigKeySettings = "deemix_settings"

// NormalizeOctalMode parses an octal permission string like "0775" or "775"
// (bounded to 0000..0777) and returns a canonical 4-digit octal string, or
// fallback if empty/invalid.
func NormalizeOctalMode(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o777 {
		return fallback
	}
	return fmt.Sprintf("%04o", v)
}

func (s Settings) FolderMode() os.FileMode {
	v, err := strconv.ParseUint(NormalizeOctalMode(s.FolderPermissions, "0755"), 8, 32)
	if err != nil {
		return 0o755
	}
	return os.FileMode(v)
}

func (s Settings) FileMode() os.FileMode {
	v, err := strconv.ParseUint(NormalizeOctalMode(s.FilePermissions, "0644"), 8, 32)
	if err != nil {
		return 0o644
	}
	return os.FileMode(v)
}

// LoadSettings reads the admin-saved settings blob, falling back to
// DefaultSettings on first run or a corrupt/missing row - mirroring
// settings.js's load()'s never-fail-startup behavior.
func LoadSettings(sqlDB *sql.DB) Settings {
	raw, ok, err := db.GetAdminConfig(sqlDB, adminConfigKeySettings)
	if err != nil || !ok {
		return DefaultSettings()
	}
	s := DefaultSettings()
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return DefaultSettings()
	}
	return s
}

// SaveSettings persists the whole settings blob as one admin_config row.
func SaveSettings(sqlDB *sql.DB, s Settings) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return db.SetAdminConfig(sqlDB, adminConfigKeySettings, string(raw))
}
