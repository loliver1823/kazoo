package main

// homeLocalMethods stay on the device when Kazoo is connected to a home
// library: they use this PC's dialogs, files, tools, or personal
// preferences. Every other method runs on the home server. A test checks
// that each App method is either here or answered by the server.
var homeLocalMethods = map[string]bool{
	// The app itself.
	"GetAppVersion": true, "CheckForUpdate": true, "ApplyUpdate": true, "Quit": true,
	"LogStatusConsole": true, "GetServeCapabilities": true, "SomeoneAtPC": true,
	// This PC's preferences. Settings combine them with the server's shared
	// download settings (home_client.go).
	"LoadSettings": true, "SaveSettings": true,
	"LoadFonts": true, "SaveFonts": true, "GetFontsPath": true,
	"GetConfigPath": true, "OpenConfigFolder": true,
	"GetFetchHistory": true, "AddFetchHistory": true, "ClearFetchHistory": true,
	"DeleteFetchHistoryItem": true, "ClearFetchHistoryByType": true,
	"GetRecentFetches": true, "SaveRecentFetches": true,
	// Windows dialogs and folders.
	"SelectFolder": true, "SelectFile": true, "SelectAudioFiles": true, "SelectImageVideo": true,
	"SelectLyricsFiles": true, "SelectLyricsFolder": true, "OpenFolder": true, "GetImageInfo": true,
	"ExportFailedDownloads": true, "CreateLogFile": true, "CreateM3U8File": true,
	// Tools that work on files of this PC.
	"IsFFmpegInstalled": true, "IsFFprobeInstalled": true, "CheckFFmpegInstalled": true,
	"DownloadFFmpeg": true, "GetBrewPath": true, "IsBrewFFmpegInstalled": true, "InstallFFmpegWithBrew": true,
	"ConvertAudio": true, "ResampleAudio": true, "DecodeAudioForAnalysis": true, "SaveSpectrumImage": true,
	"GetFlacInfoBatch": true, "GetFileSizes": true, "ListDirectoryFiles": true, "ListAudioFilesInDir": true,
	"ReadFileMetadata": true, "PreviewRenameFiles": true, "RenameFilesByMetadata": true, "RenameFileTo": true,
	"ReadTextFile": true, "ReadFileAsBase64": true, "ReadImageAsBase64": true,
	"ScanLyricsFolder": true, "ReadEmbeddedLyrics": true, "ExtractLyricsToLRC": true, "SaveLyrics": true,
	// Connecting to a home library.
	"HomeStatus": true, "HomeDiscover": true, "HomeConnect": true, "HomeCall": true, "HomeDisconnect": true,
}
