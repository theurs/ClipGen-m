package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unsafe"

	"github.com/getlantern/systray"
	"github.com/micmonay/keybd_event"
	"github.com/ncruces/zenity"
	"golang.design/x/clipboard"
	"golang.design/x/hotkey"
	"gopkg.in/yaml.v3"

	_ "image/jpeg"

	_ "golang.org/x/image/bmp"
)

// ==========================================================
// GLOBALS & WINAPI
// ==========================================================

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")

	openClipboard              = user32.NewProc("OpenClipboard")
	closeClipboard             = user32.NewProc("CloseClipboard")
	getClipboardData           = user32.NewProc("GetClipboardData")
	isClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	globalLock                 = kernel32.NewProc("GlobalLock")
	globalUnlock               = kernel32.NewProc("GlobalUnlock")
	globalSize                 = kernel32.NewProc("GlobalSize")
	dragQueryFile              = shell32.NewProc("DragQueryFileW")
	findWindow                 = user32.NewProc("FindWindowW")
	setForegroundWindow        = user32.NewProc("SetForegroundWindow")

	// Новые функции для управления видимостью
	enumClipboardFormats       = user32.NewProc("EnumClipboardFormats")
	emptyClipboard             = user32.NewProc("EmptyClipboard")
	setClipboardData           = user32.NewProc("SetClipboardData")
	globalAlloc                = kernel32.NewProc("GlobalAlloc")
	globalFree                 = kernel32.NewProc("GlobalFree")
	memMove                    = kernel32.NewProc("RtlMoveMemory")
	getClipboardOwner          = user32.NewProc("GetClipboardOwner")
	getWindowThreadProcessId   = user32.NewProc("GetWindowThreadProcessId")
	getClipboardFormatName     = user32.NewProc("GetClipboardFormatNameW")
	addClipboardFormatListener = user32.NewProc("AddClipboardFormatListener")
	createWindowEx             = user32.NewProc("CreateWindowExW")
	defWindowProc              = user32.NewProc("DefWindowProcW")
	registerClassEx            = user32.NewProc("RegisterClassExW")
	getMessage                 = user32.NewProc("GetMessageW")
	translateMessage           = user32.NewProc("TranslateMessage")
	dispatchMessage            = user32.NewProc("DispatchMessageW")
	getModuleHandle            = kernel32.NewProc("GetModuleHandleW")
	openProcess                = kernel32.NewProc("OpenProcess")
	closeHandle                = kernel32.NewProc("CloseHandle")
	queryFullProcessImageName  = kernel32.NewProc("QueryFullProcessImageNameW")
	shGetKnownFolderPath       = shell32.NewProc("SHGetKnownFolderPath")
	coTaskMemFree              = ole32.NewProc("CoTaskMemFree")
)

const (
	CF_BITMAP                         = 2
	CF_DIB                            = 8
	CF_HDROP                          = 15
	CF_DIBV5                          = 17
	MOD_NOREPEAT                      = 0x4000
	GMEM_MOVEABLE                     = 0x0002
	WM_CLIPBOARDUPDATE                = 0x031D
	PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
)

// Тайминги локальной эмуляции клавиш и проверки буфера обмена.
const (
	// keyEmulationPause — микропауза для локальной эмуляции клавиш (Ctrl+C / Ctrl+V).
	keyEmulationPause = 20 * time.Millisecond
	// copySelectionTimeout — максимальное ожидание обновления буфера после Ctrl+C.
	copySelectionTimeout = 100 * time.Millisecond
	// copySelectionPollStep — шаг проверки буфера при ожидании копирования.
	copySelectionPollStep = 10 * time.Millisecond
	// clipboardRestoreDelay — пауза перед восстановлением буфера обмена.
	// Нужна, чтобы целевое приложение успело прочитать вставленный текст из буфера.
	clipboardRestoreDelay = 150 * time.Millisecond
)

type BITMAPFILEHEADER struct {
	BfType      uint16
	BfSize      uint32
	BfReserved1 uint16
	BfReserved2 uint16
	BfOffBits   uint32
}

// ClipboardSnapshot хранит данные одного формата буфера для бэкапа
type ClipboardSnapshot struct {
	Format uint32
	Data   []byte
}

func tryOpenClipboard() (bool, error) {
	for i := 0; i < 20; i++ {
		r, _, _ := openClipboard.Call(0)
		if r != 0 {
			return true, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false, fmt.Errorf("не удалось открыть буфер обмена (занят другим приложением)")
}

/**
 * captureClipboardSnapshot делает полный снимок всех текущих данных в буфере обмена.
 * Возвращает срез снимков и ошибку, если не удалось получить доступ к буферу.
 */
func captureClipboardSnapshot() ([]ClipboardSnapshot, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var snapshots []ClipboardSnapshot

	// Буфер может быть временно занят другим приложением - пробуем несколько раз.
	ok, err := tryOpenClipboard()
	if !ok {
		return nil, err
	}
	defer closeClipboard.Call()

	format := uint32(0)
	for {
		res, _, _ := enumClipboardFormats.Call(uintptr(format))
		format = uint32(res)
		if format == 0 {
			break
		}

		// Пропускаем GDI-объекты (Bitmap, Metafile и т.д.), которые не являются блоками памяти.
		// Попытка вызвать GlobalSize на них приведет к Access Violation.
		if format == 2 || format == 3 || format == 9 || format == 14 {
			continue
		}

		handle, _, _ := getClipboardData.Call(uintptr(format))
		if handle == 0 {
			log.Printf("WARNING: не удалось получить данные для формата %d", format)
			continue
		}

		size, _, _ := globalSize.Call(handle)
		if size == 0 {
			continue
		}

		data := make([]byte, size)

		uPtr, _, _ := globalLock.Call(handle)
		if uPtr != 0 {
			// Линтер допускает конвертацию указателя Go в uintptr непосредственно в аргументах вызова.
			// uPtr является системным адресом и не перемещается сборщиком мусора Go.
			memMove.Call(uintptr(unsafe.Pointer(&data[0])), uPtr, size)
			globalUnlock.Call(handle)

			snapshots = append(snapshots, ClipboardSnapshot{
				Format: format,
				Data:   data,
			})
		}
	}

	log.Printf("Захвачено форматов буфера для бэкапа: %d", len(snapshots))
	return snapshots, nil
}

/**
 * restoreClipboardSnapshot очищает буфер и записывает в него сохраненные ранее данные.
 * Возвращает ошибку, если не удалось открыть буфер для записи.
 */
func restoreClipboardSnapshot(snapshots []ClipboardSnapshot) error {
	if len(snapshots) == 0 {
		return nil
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Буфер может быть временно занят другим приложением - пробуем несколько раз.
	ok, err := tryOpenClipboard()
	if !ok {
		return err
	}
	defer closeClipboard.Call()

	emptyClipboard.Call()

	restoredCount := 0
	for _, snap := range snapshots {
		size := uintptr(len(snap.Data))
		if size == 0 {
			continue
		}

		hMem, _, _ := globalAlloc.Call(GMEM_MOVEABLE, size)
		if hMem == 0 {
			log.Printf("ERROR: GlobalAlloc не смог выделить %d байт для формата %d", size, snap.Format)
			continue
		}

		uPtr, _, _ := globalLock.Call(hMem)
		if uPtr != 0 {
			// Прямое копирование из Go-памяти в системную память Windows.
			memMove.Call(uPtr, uintptr(unsafe.Pointer(&snap.Data[0])), size)
			globalUnlock.Call(hMem)

			res, _, _ := setClipboardData.Call(uintptr(snap.Format), hMem)
			if res == 0 {
				log.Printf("ERROR: SetClipboardData не принял формат %d", snap.Format)
				globalFree.Call(hMem)
			} else {
				restoredCount++
			}
		} else {
			globalFree.Call(hMem)
		}
	}

	log.Printf("Восстановлено форматов буфера из бэкапа: %d", restoredCount)
	return nil
}

/**
 * clearClipboard очищает буфер обмена.
 * Используется для восстановления исходного (пустого) состояния буфера.
 */
func clearClipboard() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ok, err := tryOpenClipboard()
	if !ok {
		return err
	}
	defer closeClipboard.Call()

	emptyClipboard.Call()
	return nil
}

/**
 * restoreClipboardAfterPaste возвращает буфер обмена к исходному состоянию после вставки.
 * Пауза нужна, чтобы целевое приложение успело прочитать вставленный текст из буфера.
 * saved — удалось ли получить снимок буфера; pasted — была ли выполнена вставка.
 */
func restoreClipboardAfterPaste(snapshot []ClipboardSnapshot, saved, pasted bool) {
	if !saved {
		return
	}
	if pasted {
		time.Sleep(clipboardRestoreDelay)
	}
	if len(snapshot) == 0 {
		// Исходный буфер был пустым — возвращаем пустое состояние.
		if err := clearClipboard(); err != nil {
			log.Printf("WARNING: не удалось очистить буфер обмена: %v", err)
		}
		return
	}
	if err := restoreClipboardSnapshot(snapshot); err != nil {
		log.Printf("WARNING: не удалось восстановить буфер обмена: %v", err)
	}
}

// ==========================================================
// CONFIG STRUCTURES
// ==========================================================

type Config struct {
	EditorPath      string   `yaml:"editor_path"`
	LLMPath         string   `yaml:"llm_path"`
	SystemPrompt    string   `yaml:"system_prompt"`
	AppToggleHotkey string   `yaml:"app_toggle_hotkey"`
	SaveScreenshots bool     `yaml:"save_screenshots,omitempty"`
	LogLayoutSwitch bool     `yaml:"log_layout_switch,omitempty"`
	Actions         []Action `yaml:"actions"`
}

type Action struct {
	Name       string `yaml:"name"`
	Hotkey     string `yaml:"hotkey"`
	Prompt     string `yaml:"prompt,omitempty"`
	LLMArgs    string `yaml:"llm_args,omitempty"`
	InputType  string `yaml:"input_type"`
	OutputMode string `yaml:"output_mode,omitempty"`
}

type HotkeyControl struct {
	hk   *hotkey.Hotkey
	quit chan struct{}
}

var (
	//go:embed icon.ico
	iconNormal []byte

	//go:embed icon_wait.ico
	iconWait []byte

	//go:embed icon_stop.ico
	iconStop []byte

	config       Config
	logFile      *os.File
	inputHistory = make(map[string]string)

	hotkeyMutex   sync.Mutex
	activeHotkeys []HotkeyControl
	actionChan    = make(chan Action, 10)

	layoutSwitchMutex       sync.Mutex
	suppressScreenshotCount atomic.Int32
	logLayoutSwitchEnabled  atomic.Bool
	layoutLogMutex          sync.Mutex
	lastLayoutSwitchTime    time.Time
	lastLayoutSwitchOut     string
)

// ==========================================================
// MAIN & LIFECYCLE
// ==========================================================

func main() {
	setupLogging()
	defer logFile.Close()
	setupCrashOutput()

	log.Println("=== ClipGen-m Запущен ===")

	if err := clipboard.Init(); err != nil {
		log.Fatalf("FATAL: Ошибка инициализации clipboard: %v", err)
	}

	systray.Run(onReady, onExit)
}

func onReady() {
	loadIcons()
	if err := loadOrCreateConfig(); err != nil {
		log.Printf("ERROR: Ошибка загрузки конфига: %v", err)
		systray.Quit()
		return
	}
	setupTray()
	go actionProcessor()
	go startScreenshotWatcher()
	enableHotkeys()
}

func onExit() {
	disableHotkeys()
	log.Println("Завершение работы.")
}

// ==========================================================
// LOGGING
// ==========================================================

// syncWriter wraps an io.Writer and adds sync functionality
type syncWriter struct {
	file *os.File
}

func (sw *syncWriter) Write(p []byte) (n int, err error) {
	n, err = sw.file.Write(p)
	if err == nil {
		// Attempt to sync the file to ensure data is written to disk
		sw.file.Sync() // This forces OS buffer to be written to disk
	}
	return n, err
}

func setupLogging() {
	configDir, _ := os.UserConfigDir()
	appDir := filepath.Join(configDir, "clipgen-m")
	os.MkdirAll(appDir, 0755)
	logPath := filepath.Join(appDir, "clipgen.log")
	var err error
	logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		logFile, _ = os.OpenFile("clipgen.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	}

	// Use syncWriter to ensure logs are flushed to disk immediately
	syncFile := &syncWriter{file: logFile}
	log.SetOutput(syncFile)

	// Ensure the initial log message is written immediately
	log.SetFlags(log.LstdFlags | log.Lshortfile) // Add more detailed logging
}

func setupCrashOutput() {
	configDir, _ := os.UserConfigDir()
	appDir := filepath.Join(configDir, "clipgen-m")
	os.MkdirAll(appDir, 0755)
	crashPath := filepath.Join(appDir, "clipgen_crash.log")
	f, err := os.OpenFile(crashPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Printf("WARNING: не удалось открыть clipgen_crash.log: %v", err)
		return
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Printf("WARNING: не удалось включить SetCrashOutput: %v", err)
	}
	f.Close()
}

func recoverAndLog(where string) {
	if r := recover(); r != nil {
		log.Printf("PANIC in %s: %v\n%s", where, r, debug.Stack())
	}
}

func openLogFile() {
	configDir, _ := os.UserConfigDir()
	logPath := filepath.Join(configDir, "clipgen-m", "clipgen.log")
	cmd := exec.Command(config.EditorPath, logPath)
	if err := cmd.Start(); err != nil {
		exec.Command("notepad.exe", logPath).Start()
	}
}

func openConfigFile() {
	openFileInConfigDir("config.yaml")
}

func openFileInConfigDir(filename string) {
	configDir, _ := os.UserConfigDir()
	filePath := filepath.Join(configDir, "clipgen-m", filename)

	// Если файла нет — создаем пустой, чтобы редактор не ругался (опционально)
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		os.WriteFile(filePath, []byte(""), 0644)
	}

	cmd := exec.Command(config.EditorPath, filePath)
	if err := cmd.Start(); err != nil {
		exec.Command("notepad.exe", filePath).Start()
	}
}

// ==========================================================
// ACTION HANDLER
// ==========================================================

func actionProcessor() {
	for action := range actionChan {
		go handleAction(action)
	}
}

func handleAction(action Action) {
	defer recoverAndLog("handleAction:" + action.InputType)
	log.Printf("Запуск действия: %s [%s]", action.Name, action.InputType)

	// Переключение раскладки использует собственный быстрый цикл без иконки ожидания.
	if action.InputType == "layout_switch" {
		handleLayoutSwitch(action)
		return
	}

	// Делаем снимок буфера до любых манипуляций (включая copySelection)
	snapshot, errSnap := captureClipboardSnapshot()
	if errSnap != nil {
		log.Printf("Ошибка создания снимка буфера: %v", errSnap)
	}

	systray.SetIcon(iconWait)
	defer systray.SetIcon(iconNormal)
	time.Sleep(250 * time.Millisecond)

	var resultText string
	var err error

	switch action.InputType {
	case "auto":
		resultText, err = handleAutoAction(action)
	case "files":
		resultText, err = handleFilesAction(action)
	case "image":
		resultText, err = handleImageAction(action)
	case "text":
		resultText, err = handleTextAction(action)
	}

	if err != nil {
		zenity.Error(fmt.Sprintf("Ошибка выполнения:\n%v", err),
			zenity.Title("ClipGen Error"),
			zenity.Icon(zenity.ErrorIcon))
		log.Printf("ERROR: %v", err)
		_ = restoreClipboardSnapshot(snapshot)
		return
	}

	if resultText == "" {
		log.Println("Результат пустой (действие отменено или модель промолчала).")
		_ = restoreClipboardSnapshot(snapshot)
		return
	}

	log.Println("Успех. Вывод результата.")
	switch action.OutputMode {
	case "notepad", "editor":
		if err := showInEditor(resultText); err != nil {
			log.Printf("Ошибка открытия редактора: %v", err)
		}
		_ = restoreClipboardSnapshot(snapshot)
	default:
		// Пишем результат ИИ в буфер для вставки
		clipboard.Write(clipboard.FmtText, []byte(resultText))
		time.Sleep(keyEmulationPause)
		paste()

		// Даем приложению-приемнику время вычитать текст из буфера, прежде чем вернуть бэкап
		time.Sleep(clipboardRestoreDelay)
		_ = restoreClipboardSnapshot(snapshot)
	}
}

// ==========================================================
// PUNTO SWITCHER LOGIC
// ==========================================================

var (
	engToRus = map[rune]rune{
		'`': 'ё', 'q': 'й', 'w': 'ц', 'e': 'у', 'r': 'к', 't': 'е', 'y': 'н', 'u': 'г', 'i': 'ш', 'o': 'щ', 'p': 'з', '[': 'х', ']': 'ъ',
		'a': 'ф', 's': 'ы', 'd': 'в', 'f': 'а', 'g': 'п', 'h': 'р', 'j': 'о', 'k': 'л', 'l': 'д', ';': 'ж', '\'': 'э',
		'z': 'я', 'x': 'ч', 'c': 'с', 'v': 'м', 'b': 'и', 'n': 'т', 'm': 'ь', ',': 'б', '.': 'ю', '/': '.',
		'~': 'Ё', 'Q': 'Й', 'W': 'Ц', 'E': 'У', 'R': 'К', 'T': 'Е', 'Y': 'Н', 'U': 'Г', 'I': 'Ш', 'O': 'Щ', 'P': 'З', '{': 'Х', '}': 'Ъ',
		'A': 'Ф', 'S': 'Ы', 'D': 'В', 'F': 'А', 'G': 'П', 'H': 'Р', 'J': 'О', 'K': 'Л', 'L': 'Д', ':': 'Ж', '"': 'Э',
		'Z': 'Я', 'X': 'Ч', 'C': 'С', 'V': 'М', 'B': 'И', 'N': 'Т', 'M': 'Ь', '<': 'Б', '>': 'Ю', '?': ',',
		'@': '"', '#': '№', '$': ';', '^': ':', '&': '?', '|': '/',
	}
	rusToEng = make(map[rune]rune)
)

func init() {
	for k, v := range engToRus {
		rusToEng[v] = k
	}
}

// isPunctMark проверяет, меняется ли этот знак между RU и EN раскладками
func isPunctMark(r rune) bool {
	switch r {
	case '.', ',', '/', '?', '@', '"', '#', '№', '$', ';', '^', ':', '&', '|':
		return true
	}
	return false
}

// isRuLetterKey проверяет, является ли символ клавишей русской буквы на US-клавиатуре:
// [ (х), ] (ъ), ; (ж), ' (э), , (б), . (ю), ` (ё)
func isRuLetterKey(r rune) bool {
	switch r {
	case '[', ']', ';', '\'', ',', '.', '`',
		'{', '}', ':', '"', '<', '>', '~':
		return true
	}
	return false
}

// isEnclosingBracket проверяет парные скобки/кавычки вокруг слова ([ok], 'word', "text")
func isEnclosingBracket(runes []rune, i int) bool {
	r := runes[i]
	var closeChar rune
	switch r {
	case '[':
		closeChar = ']'
	case '{':
		closeChar = '}'
	case '\'':
		closeChar = '\''
	case '"':
		closeChar = '"'
	default:
		return false
	}
	for j := i + 1; j < len(runes); j++ {
		if unicode.IsSpace(runes[j]) {
			return false
		}
		if runes[j] == closeChar && (j+1 == len(runes) || unicode.IsSpace(runes[j+1])) {
			return true
		}
	}
	return false
}

/**
 * switchLayout переключает раскладку текста пословно.
 *
 * Строка разбивается на слова (максимальные последовательности букв) и разделители
 * (пробелы, переводы строк, знаки препинания, цифры). Каждое слово конвертируется
 * независимо: слово с кириллицей переводится в латиницу, слово с латиницей — в кириллицу.
 * Разделители между словами остаются без изменений, поэтому смешанный текст
 * (русский + английский) обрабатывается корректно.
 */
func switchLayout(text string) string {
	if text == "" {
		return text
	}

	runes := []rune(text)
	var builder strings.Builder
	builder.Grow(len(text))

	for i := 0; i < len(runes); {
		r := runes[i]

		// Префикс команды перед кириллицей (.туц -> /new, "user -> @user, №tag -> #tag)
		isCmdPrefix := isPunctMark(r) &&
			(i == 0 || unicode.IsSpace(runes[i-1])) &&
			(i+1 < len(runes) && unicode.Is(unicode.Cyrillic, runes[i+1]))

		// Русская буква на знаковой клавише в начале слова ([jhjij -> хорошо, 'nj -> это)
		isStartRuLetter := isRuLetterKey(r) && !isEnclosingBracket(runes, i) &&
			(i == 0 || unicode.IsSpace(runes[i-1])) &&
			(i+1 < len(runes) && unicode.Is(unicode.Latin, runes[i+1]))

		if !unicode.IsLetter(r) && !isCmdPrefix && !isStartRuLetter {
			// Разделитель (пробел, перевод строки, знак препинания, цифра) — оставляем как есть.
			builder.WriteRune(r)
			i++
			continue
		}

		start := i
		if isCmdPrefix || isStartRuLetter {
			i++
		}

		// Собираем буквы слова (включая русские буквы на знаковых клавишах: yf[th, cb[, rjhj,rf, k.,jdm)
		for i < len(runes) {
			curr := runes[i]
			if unicode.IsLetter(curr) {
				i++
			} else if isRuLetterKey(curr) {
				// Не захватываем закрывающую парную скобку/кавычку (например, [ok] -> [щл])
				if start > 0 && ((runes[start-1] == '[' && curr == ']') ||
					(runes[start-1] == '{' && curr == '}') ||
					(runes[start-1] == '\'' && curr == '\'') ||
					(runes[start-1] == '"' && curr == '"')) {
					break
				}
				if i+1 == len(runes) || !unicode.IsDigit(runes[i+1]) {
					i++
				} else {
					break
				}
			} else {
				break
			}
		}

		// Захватываем прилипшие суффиксы (ыгку, -> sure?, ghbdtn? -> привет,)
		for i < len(runes) && isPunctMark(runes[i]) {
			if i+1 < len(runes) && unicode.IsLetter(runes[i+1]) {
				break // Внутри составных слов (file.txt) не трогаем
			}
			i++
		}

		builder.WriteString(convertWord(runes[start:i]))
	}

	return builder.String()
}

/**
 * convertWord конвертирует одно слово в противоположную раскладку.
 * Направление перевода определяется по содержимому самого слова.
 */
func convertWord(word []rune) string {
	hasCyrillic, hasLatin := false, false
	for _, r := range word {
		if unicode.Is(unicode.Cyrillic, r) {
			hasCyrillic = true
		} else if unicode.Is(unicode.Latin, r) {
			hasLatin = true
		}
	}

	var builder strings.Builder
	builder.Grow(len(word))
	for _, r := range word {
		builder.WriteRune(convertRune(r, hasCyrillic, hasLatin))
	}
	return builder.String()
}

/**
 * convertRune переводит один символ в противоположную раскладку.
 * Слово целиком на кириллице переводится в латиницу, слово целиком на латинице — в кириллицу.
 * В слове со смешанными алфавитами каждый символ переводится по своему алфавиту.
 */
func convertRune(r rune, hasCyrillic, hasLatin bool) rune {
	switch {
	case unicode.Is(unicode.Cyrillic, r):
		if hasLatin && !hasCyrillic {
			return r
		}
		if converted, ok := rusToEng[r]; ok {
			return converted
		}
	case unicode.Is(unicode.Latin, r):
		if hasCyrillic && !hasLatin {
			return r
		}
		if converted, ok := engToRus[r]; ok {
			return converted
		}
	default:
		// Конвертируем прилипший префикс по направлению слова
		if hasCyrillic && !hasLatin {
			if converted, ok := rusToEng[r]; ok {
				return converted
			}
		} else if hasLatin && !hasCyrillic {
			if converted, ok := engToRus[r]; ok {
				return converted
			}
		}
	}
	return r
}

/**
 * handleLayoutSwitch выполняет переключение раскладки выделенного текста.
 * Буфер обмена сохраняется ДО копирования выделения и восстанавливается после вставки,
 * поэтому исходное содержимое буфера пользователя остается прежним.
 */
func handleLayoutSwitch(action Action) {
	defer recoverAndLog("handleLayoutSwitch")

	if !layoutSwitchMutex.TryLock() {
		log.Println("layout_switch уже выполняется — повторное нажатие пропущено.")
		return
	}
	defer layoutSwitchMutex.Unlock()

	suppressScreenshotCount.Add(1)
	defer suppressScreenshotCount.Add(-1)

	// Сохраняем буфер обмена до копирования выделения (Ctrl+C перезапишет его).
	snapshot, snapErr := captureClipboardSnapshot()
	clipboardSaved := snapErr == nil
	if snapErr != nil {
		log.Printf("WARNING: не удалось сохранить буфер обмена: %v", snapErr)
	}

	// Восстанавливаем буфер обмена при любом исходе обработки.
	pasted := false
	defer func() {
		log.Printf("layout_switch: восстановление буфера (saved=%t, pasted=%t)...", clipboardSaved, pasted)
		restoreClipboardAfterPaste(snapshot, clipboardSaved, pasted)
		log.Println("layout_switch: завершено.")
	}()

	log.Println("layout_switch: вызов handleLayoutSwitchAction...")
	resultText, err := handleLayoutSwitchAction()
	if err != nil {
		log.Printf("ERROR: %v", err)
		zenity.Error(fmt.Sprintf("Ошибка выполнения:\n%v", err),
			zenity.Title("ClipGen Error"),
			zenity.Icon(zenity.ErrorIcon))
		return
	}

	if resultText == "" {
		log.Println("Результат пустой (выделение не найдено).")
		return
	}

	log.Println("Успех. Вывод результата.")
	switch action.OutputMode {
	case "notepad", "editor":
		if err := showInEditor(resultText); err != nil {
			log.Printf("Ошибка открытия редактора: %v", err)
		}
	default:
		// Пишем переведенный текст в буфер и вставляем его на место выделения.
		clipboard.Write(clipboard.FmtText, []byte(resultText))
		time.Sleep(keyEmulationPause)
		paste()
		pasted = true
		time.Sleep(keyEmulationPause)
	}
}

func handleLayoutSwitchAction() (string, error) {
	// Для смены раскладки нужен именно выделенный текст, поэтому устаревшее содержимое
	// буфера не подставляем — иначе можно затереть выделение чужим текстом.
	selectedText, err := copySelection(false)
	if err != nil {
		return "", err
	}
	log.Printf("layout_switch: switchLayout (%d байт)...", len(selectedText))
	converted := switchLayout(selectedText)
	log.Printf("layout_switch: switchLayout готово (%d байт).", len(converted))
	logLayoutSwitchResult(selectedText, converted)
	return converted, nil
}

func logLayoutSwitchResult(input, output string) {
	if !logLayoutSwitchEnabled.Load() {
		return
	}

	layoutLogMutex.Lock()
	defer layoutLogMutex.Unlock()

	now := time.Now()
	tag := ""
	if !lastLayoutSwitchTime.IsZero() && now.Sub(lastLayoutSwitchTime) <= 3*time.Second && input == lastLayoutSwitchOut {
		tag = " [UNDO?]"
	}
	lastLayoutSwitchTime = now
	lastLayoutSwitchOut = output

	configDir, _ := os.UserConfigDir()
	appDir := filepath.Join(configDir, "clipgen-m")
	os.MkdirAll(appDir, 0755)
	logPath := filepath.Join(appDir, "layout_switch.log")

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		log.Printf("WARNING: не удалось открыть layout_switch.log: %v", err)
		return
	}
	defer f.Close()

	fmt.Fprintf(f, "[%s]%s %q -> %q\n", now.Format("2006/01/02 15:04:05"), tag, input, output)
}

// ==========================================================
// AI LOGIC
// ==========================================================

func handleAutoAction(action Action) (string, error) {
	log.Println("Режим 'auto': определяем тип данных в буфере...")
	imageBytes := clipboard.Read(clipboard.FmtImage)
	if len(imageBytes) == 0 {
		var apiErr error
		imageBytes, apiErr = getClipboardImageViaAPI()
		if apiErr != nil {
			log.Printf("API fallback: %v", apiErr)
		}
	}
	if len(imageBytes) > 0 {
		return processImage(imageBytes, action)
	}
	files, _ := getClipboardFiles()
	if len(files) > 0 {
		return processFiles(files, action)
	}
	clipboardText, err := copySelection(true)
	if err == nil && len(clipboardText) > 0 {
		cleanedPath := strings.Trim(strings.TrimSpace(clipboardText), "\"")
		if isImageFile(cleanedPath) {
			log.Printf("В буфере найден путь к картинке: %s", cleanedPath)
			return processFiles([]string{cleanedPath}, action)
		}
		return processText(clipboardText, action)
	}
	return "", fmt.Errorf("буфер пуст или формат не поддерживается")
}

func handleTextAction(action Action) (string, error) {
	clipboardText, err := copySelection(true)
	if err != nil {
		return "", err
	}
	return processText(clipboardText, action)
}

func handleImageAction(action Action) (string, error) {
	imageBytes := clipboard.Read(clipboard.FmtImage)
	if len(imageBytes) == 0 {
		var err error
		imageBytes, err = getClipboardImageViaAPI()
		if err != nil {
			log.Printf("WinAPI image read failed: %v", err)
		}
	}
	if len(imageBytes) == 0 {
		text, err := copySelection(true)
		if err == nil {
			cleanedPath := strings.Trim(strings.TrimSpace(text), "\"")
			if isImageFile(cleanedPath) {
				log.Printf("Загружаем изображение по пути из буфера: %s", cleanedPath)
				fileBytes, err := os.ReadFile(cleanedPath)
				if err == nil {
					imageBytes = fileBytes
				}
			}
		}
	}
	if len(imageBytes) == 0 {
		return "", fmt.Errorf("буфер не содержит изображения или пути к нему")
	}
	return processImage(imageBytes, action)
}

func handleFilesAction(action Action) (string, error) {
	files, err := getClipboardFiles()
	if err != nil || len(files) == 0 {
		return "", fmt.Errorf("нет файлов в буфере")
	}
	return processFiles(files, action)
}

func processText(text string, action Action) (string, error) {
	log.Printf("Символов: %d", len(text))
	basePrompt := strings.Replace(action.Prompt, "{{.clipboard}}", text, 1)
	finalPrompt, pErr := preparePrompt(basePrompt, action.Name)
	if pErr != nil {
		return "", nil // User canceled
	}
	return runLLM(finalPrompt, nil, action.LLMArgs)
}

func processImage(imageBytes []byte, action Action) (string, error) {
	img, _, decodeErr := image.Decode(bytes.NewReader(imageBytes))
	if decodeErr != nil {
		return "", fmt.Errorf("ошибка декодирования: %v", decodeErr)
	}
	tempFile, err := saveImageToTemp(img)
	if err != nil {
		return "", err
	}
	defer os.Remove(tempFile)
	// Удаляем тег {{.clipboard}}, так как в режиме картинки данные передаются как вложение, а не текст
	cleanPrompt := strings.ReplaceAll(action.Prompt, "{{.clipboard}}", "")
	finalPrompt, pErr := preparePrompt(cleanPrompt, action.Name) // Используем очищенный промпт
	if pErr != nil {
		return "", nil
	}
	return runLLM(finalPrompt, []string{tempFile}, action.LLMArgs)
}

func processFiles(files []string, action Action) (string, error) {
	var finalFileList []string
	var imageExtensions = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".bmp": true, ".webp": true}
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f))
		if imageExtensions[ext] {
			finalFileList = append(finalFileList, f)
		} else {
			finalFileList = append(finalFileList, f)
		}
	}
	// Очищаем промпт от текстового тега, чтобы не путать логику мультимодальных моделей
	cleanPrompt := strings.ReplaceAll(action.Prompt, "{{.clipboard}}", "")
	finalPrompt, err := preparePrompt(cleanPrompt, action.Name) // Используем очищенный промпт
	if err != nil {
		return "", nil
	}
	return runLLM(finalPrompt, finalFileList, action.LLMArgs)
}

// ==========================================================
// HELPERS
// ==========================================================

func isImageFile(path string) bool {
	path = strings.Trim(strings.TrimSpace(path), "\"")
	if len(path) > 260 || strings.ContainsAny(path, "<>\"|?*") {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".bmp", ".webp":
		return true
	}
	return false
}

func preparePrompt(promptTmpl string, actionName string) (string, error) {
	if strings.Contains(promptTmpl, "{{ask_user}}") {
		defaultInput := inputHistory[actionName]
		windowTitle := fmt.Sprintf("ClipGen: %s", actionName)

		go func() {
			time.Sleep(200 * time.Millisecond)
			titlePtr, _ := syscall.UTF16PtrFromString(windowTitle)
			hwnd, _, _ := findWindow.Call(0, uintptr(unsafe.Pointer(titlePtr)))
			if hwnd != 0 {
				setForegroundWindow.Call(hwnd)
			}
		}()

		userInput, err := zenity.Entry("Что нужно сделать с этими данными?",
			zenity.Title(windowTitle),
			zenity.EntryText(defaultInput))

		if err != nil {
			return "", err
		}
		if userInput == "" {
			return "", fmt.Errorf("ввод пустой")
		}

		inputHistory[actionName] = userInput
		return strings.Replace(promptTmpl, "{{ask_user}}", userInput, 1), nil
	}
	return promptTmpl, nil
}

func runLLM(prompt string, filePaths []string, args string) (string, error) {
	var argList []string
	if config.SystemPrompt != "" {
		argList = append(argList, "-s", config.SystemPrompt)
	}
	if args != "" {
		argList = append(argList, strings.Fields(args)...)
	}
	for _, f := range filePaths {
		argList = append(argList, "-f", f)
	}
	log.Printf("LLM CMD: %s %v", config.LLMPath, argList)
	cmd := exec.Command(config.LLMPath, argList...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Stdin = strings.NewReader(prompt)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	start := time.Now()
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("LLM error: %v | stderr: %s", err, stderr.String())
	}
	log.Printf("LLM выполнено за %v. Размер ответа: %d", time.Since(start), out.Len())
	return strings.TrimSpace(out.String()), nil
}

func getClipboardImageViaAPI() ([]byte, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r, _, _ := isClipboardFormatAvailable.Call(CF_DIB)
	if r == 0 {
		return nil, fmt.Errorf("CF_DIB не доступен")
	}
	if success, err := tryOpenClipboard(); !success {
		return nil, err
	}
	defer closeClipboard.Call()
	hMem, _, _ := getClipboardData.Call(CF_DIB)
	if hMem == 0 {
		return nil, fmt.Errorf("GetClipboardData failed")
	}
	pData, _, _ := globalLock.Call(hMem)
	if pData == 0 {
		return nil, fmt.Errorf("GlobalLock failed")
	}
	defer globalUnlock.Call(hMem)
	memSize, _, _ := globalSize.Call(hMem)
	if memSize < 4 {
		return nil, fmt.Errorf("слишком маленький размер CF_DIB: %d", memSize)
	}
	dibData := make([]byte, memSize)
	// Используем прямой системный вызов для копирования памяти, чтобы избежать предупреждений unsafeptr
	memMove.Call(uintptr(unsafe.Pointer(&dibData[0])), pData, memSize)
	infoHeaderSize := binary.LittleEndian.Uint32(dibData[0:4])
	header := BITMAPFILEHEADER{
		BfType:    0x4D42,
		BfSize:    uint32(14 + memSize),
		BfOffBits: uint32(14 + infoHeaderSize),
	}
	buf := new(bytes.Buffer)
	binary.Write(buf, binary.LittleEndian, &header)
	buf.Write(dibData)
	return buf.Bytes(), nil
}

func getClipboardFiles() ([]string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if success, err := tryOpenClipboard(); !success {
		return nil, err
	}
	defer closeClipboard.Call()
	hDrop, _, _ := getClipboardData.Call(CF_HDROP)
	if hDrop == 0 {
		return nil, nil
	}
	cnt, _, _ := dragQueryFile.Call(hDrop, 0xFFFFFFFF, 0, 0)
	if cnt == 0 {
		return nil, nil
	}
	var files []string
	for i := uintptr(0); i < cnt; i++ {
		lenRet, _, _ := dragQueryFile.Call(hDrop, i, 0, 0)
		if lenRet == 0 {
			continue
		}
		buf := make([]uint16, lenRet+1)
		dragQueryFile.Call(hDrop, i, uintptr(unsafe.Pointer(&buf[0])), lenRet+1)
		files = append(files, syscall.UTF16ToString(buf))
	}
	return files, nil
}

/**
 * copySelection копирует выделение (Ctrl+C) и дожидается обновления буфера обмена.
 * Если буфер не изменился и allowFallback == true, возвращается прежнее содержимое буфера
 * (нужно для сценариев "взять текст из буфера"). При allowFallback == false возвращается
 * ошибка, чтобы случайно не затереть выделение устаревшим содержимым.
 */
func copySelection(allowFallback bool) (string, error) {
	log.Printf("copySelection: старт (allowFallback=%t)", allowFallback)
	originalContent := clipboard.Read(clipboard.FmtText)
	log.Printf("copySelection: исходный буфер (%d байт), эмуляция Ctrl+C", len(originalContent))
	kb, err := keybd_event.NewKeyBonding()
	if err != nil {
		return "", err
	}
	kb.SetKeys(keybd_event.VK_C)
	kb.HasCTRL(true)
	kb.Launching()
	time.Sleep(keyEmulationPause)

	startTime := time.Now()
	for time.Since(startTime) < copySelectionTimeout {
		newContent := clipboard.Read(clipboard.FmtText)
		if len(newContent) > 0 && !bytes.Equal(newContent, originalContent) {
			log.Printf("copySelection: получено выделение (%d байт)", len(newContent))
			return string(newContent), nil
		}
		time.Sleep(copySelectionPollStep)
	}

	if allowFallback && len(originalContent) > 0 {
		log.Printf("copySelection: таймаут, fallback (%d байт)", len(originalContent))
		return string(originalContent), nil
	}
	return "", fmt.Errorf("буфер обмена не изменился (выделение не скопировано)")
}

func paste() {
	kb, err := keybd_event.NewKeyBonding()
	if err != nil {
		return
	}
	kb.SetKeys(keybd_event.VK_V)
	kb.HasCTRL(true)
	kb.Launching()
}

func showInEditor(content string) error {
	tempFile, err := saveTextToTemp(content)
	if err != nil {
		return err
	}
	log.Printf("Открываем редактор: %s %s", config.EditorPath, tempFile)
	cmd := exec.Command(config.EditorPath, tempFile)
	return cmd.Start()
}

func saveImageToTemp(img image.Image) (string, error) {
	tempFile, err := os.CreateTemp("", "clipgen-img-*.png")
	if err != nil {
		return "", err
	}
	defer tempFile.Close()
	return tempFile.Name(), png.Encode(tempFile, img)
}

func saveTextToTemp(content string) (string, error) {
	tempFile, err := os.CreateTemp("", "clipgen-txt-*.txt")
	if err != nil {
		return "", err
	}
	tempFile.Write([]byte{0xEF, 0xBB, 0xBF})
	tempFile.WriteString(content)
	tempFile.Close()
	return tempFile.Name(), nil
}

// ==========================================================
// TRAY & CONFIG & HOTKEYS
// ==========================================================

func setupTray() {
	systray.SetIcon(iconNormal)
	systray.SetTitle("ClipGen-m")

	mToggle := systray.AddMenuItemCheckbox("Активен", "Включить/Выключить обработку клавиш", true)
	mSaveScreenshots := systray.AddMenuItemCheckbox("Сохранять скриншоты", "Автоматически сохранять скриншоты в Загрузки", config.SaveScreenshots)
	mLogLayout := systray.AddMenuItemCheckbox("Логировать раскладку", "Записывать переключения в layout_switch.log", config.LogLayoutSwitch)

	systray.AddSeparator()
	mConfig := systray.AddMenuItem("Настройки (main)", "Редактировать config.yaml")
	mGeminillmConf := systray.AddMenuItem("Gemini Config", "Редактировать gemini.conf")
	mGroqllmConf := systray.AddMenuItem("Groq Config", "Редактировать groq.conf")
	mOpenAIConf := systray.AddMenuItem("OpenAI Config", "Редактировать openai.conf")
	mTavilyConf := systray.AddMenuItem("Tavily Config", "Редактировать tavily.conf")

	systray.AddSeparator()
	mLog := systray.AddMenuItem("ClipGen Log", "Посмотреть ошибки программы")
	mLayoutLog := systray.AddMenuItem("Layout Log", "Просмотр layout_switch.log")
	mGeminillmLog := systray.AddMenuItem("Gemini Log", "Просмотр gemini_err.log")
	mGroqllmLog := systray.AddMenuItem("Groq Log", "Просмотр groq_err.log")
	mOpenAILog := systray.AddMenuItem("OpenAI Log", "Просмотр openai_err.log")

	systray.AddSeparator()
	mReload := systray.AddMenuItem("Перезагрузка", "Применить конфиг")
	mQuit := systray.AddMenuItem("Выход", "Закрыть приложение")

	toggleHotkeyCh, err := setupToggleHotkey()
	if err != nil {
		log.Printf("WARNING: %v", err)
	}

	go func() {
		for {
			select {
			// Обработка клика по галочке "Активен"
			case <-mToggle.ClickedCh:
				if mToggle.Checked() {
					mToggle.Uncheck()
					log.Println("Приложение деактивировано пользователем (Menu).")
					disableHotkeys()
				} else {
					mToggle.Check()
					log.Println("Приложение активировано пользователем (Menu).")
					enableHotkeys()
				}
			// Обработка клика по галочке "Сохранять скриншоты"
			case <-mSaveScreenshots.ClickedCh:
				enabled := !mSaveScreenshots.Checked()
				if enabled {
					mSaveScreenshots.Check()
					log.Println("Автосохранение скриншотов включено.")
				} else {
					mSaveScreenshots.Uncheck()
					log.Println("Автосохранение скриншотов выключено.")
				}
				autoSaveScreenshots.Store(enabled)
				config.SaveScreenshots = enabled
				if err := saveBoolConfigSetting("save_screenshots", enabled); err != nil {
					log.Printf("WARNING: не удалось сохранить настройку скриншотов: %v", err)
				}
			// Обработка клика по галочке "Логировать раскладку"
			case <-mLogLayout.ClickedCh:
				enabled := !mLogLayout.Checked()
				if enabled {
					mLogLayout.Check()
					log.Println("Логирование раскладки включено.")
				} else {
					mLogLayout.Uncheck()
					log.Println("Логирование раскладки выключено.")
				}
				logLayoutSwitchEnabled.Store(enabled)
				config.LogLayoutSwitch = enabled
				if err := saveBoolConfigSetting("log_layout_switch", enabled); err != nil {
					log.Printf("WARNING: не удалось сохранить настройку логирования раскладки: %v", err)
				}
			// Обработка хоткея включения/выключения
			case <-toggleHotkeyCh:
				if mToggle.Checked() {
					mToggle.Uncheck()
					log.Println("Приложение деактивировано пользователем (Hotkey).")
					disableHotkeys()
				} else {
					mToggle.Check()
					log.Println("Приложение активировано пользователем (Hotkey).")
					enableHotkeys()
				}

			// Конфиги
			case <-mConfig.ClickedCh:
				openConfigFile()
			case <-mTavilyConf.ClickedCh:
				openFileInConfigDir("tavily.conf")
			case <-mGeminillmConf.ClickedCh:
				openFileInConfigDir("gemini.conf")
			case <-mGroqllmConf.ClickedCh:
				openFileInConfigDir("groq.conf")
			case <-mOpenAIConf.ClickedCh:
				openFileInConfigDir("openai.conf")

				// Логи
			case <-mGeminillmLog.ClickedCh:
				openFileInConfigDir("gemini_err.log")
			case <-mGroqllmLog.ClickedCh:
				openFileInConfigDir("groq_err.log")
			case <-mOpenAILog.ClickedCh:
				openFileInConfigDir("openai_err.log")
			case <-mLayoutLog.ClickedCh:
				openFileInConfigDir("layout_switch.log")
			case <-mLog.ClickedCh:
				openLogFile()

			// Системные
			case <-mReload.ClickedCh:
				log.Println("Запрос перезагрузки...")
				restartApp()
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}

func setupToggleHotkey() (chan struct{}, error) {
	ch := make(chan struct{})
	if config.AppToggleHotkey == "" {
		return ch, nil
	}
	mods, key, err := parseHotkey(config.AppToggleHotkey)
	if err != nil {
		return nil, fmt.Errorf("ошибка парсинга ToggleHotkey: %v", err)
	}
	hk := hotkey.New([]hotkey.Modifier{hotkey.Modifier(mods)}, key)
	if err := hk.Register(); err != nil {
		return nil, fmt.Errorf("не удалось зарегистрировать ToggleHotkey: %v", err)
	}
	go func() {
		for range hk.Keydown() {
			ch <- struct{}{}
		}
	}()
	log.Printf("Зарегистрирован переключатель: %s", config.AppToggleHotkey)
	return ch, nil
}

func restartApp() {
	log.Println("Подготовка к перезагрузке...")

	executable, _ := os.Executable()
	cmd := exec.Command(executable)
	if err := cmd.Start(); err != nil {
		log.Printf("Ошибка перезапуска: %v", err)
		return
	}

	systray.Quit()
}

func getConfigPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	appDir := filepath.Join(configDir, "clipgen-m")
	return filepath.Join(appDir, "config.yaml"), nil
}

func loadOrCreateConfig() error {
	path, err := getConfigPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		log.Println("Конфиг не найден, создание нового...")
		os.MkdirAll(filepath.Dir(path), 0755)
		defaultConfig := `
# --- СИСТЕМНЫЕ НАСТРОЙКИ ---
editor_path: "notepad.exe"
llm_path: "geminillm.exe"
app_toggle_hotkey: "Ctrl+F12"
system_prompt: |
  Вы работаете в Windows-утилите ClipGen-m, которая помогает отправлять запросы к ИИ-моделям через буфер обмена.
  Используйте табуляцию для разделения столбцов в таблицах, это необходимо для возможности вставки текста в Excel.
  Не добавляйте вступительные заполнители. Используй простой текст без маркдауна.

actions:
  - name: "Сменить раскладку (Punto)"
    hotkey: "Pause"
    input_type: "layout_switch"
    output_mode: "replace"
  - name: "Исправить текст (F1)"
    hotkey: "Ctrl+F1"
    prompt: |
      Подправь грамматику, пунктуацию и стиль, но не делай идеально, как в книге, не используй типографические кавычки, двоеточие, длинное тире итп, живые люди их никогда не используют. Просто сделай так, будто текст написал грамотный человек (но не заучка и не задрот). Оставь оригинальный язык текста, не переводи его на другой язык. Верни ТОЛЬКО исправленный текст.
      Текст: {{.clipboard}}
    input_type: "text"
    output_mode: "replace"
  - name: "Выполнить просьбу (F2)"
    hotkey: "Ctrl+F2"
    prompt: "Выполни просьбу:\n{{.clipboard}}"
    input_type: "text"
    output_mode: "replace"
  - name: "Перевести и показать (F3)"
    hotkey: "Ctrl+F3"
    prompt: "Переведи на русский. Верни только перевод.\n{{.clipboard}}"
    input_type: "auto"
    output_mode: "editor"
  - name: "Перевести и заменить (F4)"
    hotkey: "Ctrl+F4"
    prompt: "Переведи на русский (если уже рус - на англ). Верни только перевод.\n{{.clipboard}}"
    input_type: "text"
    output_mode: "replace"
  - name: "OCR / Текст с картинки (F6)"
    hotkey: "Ctrl+F6"
    prompt: "Извлеки весь текст с изображения. Верни только текст."
    input_type: "auto"
    output_mode: "editor"
  - name: "Умный анализ (F8)"
    hotkey: "Ctrl+F8"
    prompt: |
      Проанализируй данные из буфера обмена.
      ДАННЫЕ: {{.clipboard}}
      ЗАДАЧА ПОЛЬЗОВАТЕЛЯ: {{ask_user}}
    input_type: "auto"
    output_mode: "editor"`
		os.WriteFile(path, []byte(strings.TrimSpace(defaultConfig)), 0644)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		return err
	}
	autoSaveScreenshots.Store(config.SaveScreenshots)
	logLayoutSwitchEnabled.Store(config.LogLayoutSwitch)
	return nil
}

func saveBoolConfigSetting(key string, enabled bool) error {
	path, err := getConfigPath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("неожиданная структура config.yaml")
	}

	valStr := "false"
	if enabled {
		valStr = "true"
	}

	root := doc.Content[0]
	updated := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			root.Content[i+1].Kind = yaml.ScalarNode
			root.Content[i+1].Tag = "!!bool"
			root.Content[i+1].Value = valStr
			updated = true
			break
		}
	}
	if !updated {
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: valStr},
		)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	enc.Close()

	return os.WriteFile(path, buf.Bytes(), 0644)
}

func loadIcons() {
	/**
	 * loadIcons больше не читает файлы с диска.
	 * Иконки вшиты в бинарник через //go:embed.
	 */
	if len(iconNormal) == 0 {
		log.Println("WARNING: Normal icon is empty (embedded)")
	}
	if len(iconWait) == 0 {
		iconWait = iconNormal
	}
	if len(iconStop) == 0 {
		iconStop = iconNormal
	}
}

func disableHotkeys() {
	hotkeyMutex.Lock()
	defer hotkeyMutex.Unlock()
	systray.SetIcon(iconStop)
	systray.SetTooltip("ClipGen-m: Отключено")
	if len(activeHotkeys) == 0 {
		return
	}
	log.Println("Отмена регистрации горячих клавиш...")
	for _, control := range activeHotkeys {
		close(control.quit)
		control.hk.Unregister()
	}
	activeHotkeys = nil
}

func enableHotkeys() {
	hotkeyMutex.Lock()
	defer hotkeyMutex.Unlock()
	systray.SetIcon(iconNormal)
	systray.SetTooltip("ClipGen-m: Active")
	log.Println("Registering hotkeys...")
	for _, action := range config.Actions {
		log.Printf("Attempting to register hotkey '%s' for action '%s'", action.Hotkey, action.Name)
		mods, key, err := parseHotkey(action.Hotkey)
		if err != nil {
			log.Printf("Error parsing hotkey '%s': %v", action.Hotkey, err)
			continue
		}
		log.Printf("Parsing successful. Modifiers: %d, Key: %d for action '%s'", mods, key, action.Name)
		hk := hotkey.New([]hotkey.Modifier{hotkey.Modifier(mods)}, key)
		if err := hk.Register(); err != nil {
			log.Printf("Failed to register '%s' for action '%s': %v", action.Hotkey, action.Name, err)
			log.Printf("POSSIBLY THIS HOTKEY IS USED BY ANOTHER APPLICATION: %s", action.Hotkey)
			continue
		}
		log.Printf("SUCCESSFULLY registered hotkey '%s' for action '%s'", action.Hotkey, action.Name)
		control := HotkeyControl{hk: hk, quit: make(chan struct{})}
		activeHotkeys = append(activeHotkeys, control)
		go func(a Action, c HotkeyControl) {
			for {
				select {
				case <-c.hk.Keydown():
					log.Printf("Hotkey '%s' for action '%s' triggered", a.Hotkey, a.Name)
					actionChan <- a
				case <-c.quit:
					return
				}
			}
		}(action, control)
	}
}

// ИЗМЕНЕНИЕ: Функция теперь возвращает uint32 для модификаторов и использует флаг MOD_NOREPEAT
// ИЗМЕНЕНИЕ: Исправлена ошибка типов при смешивании uint32 и hotkey.Modifier
func parseHotkey(hotkeyStr string) (uint32, hotkey.Key, error) {
	log.Printf("Parsing hotkey: %s", hotkeyStr)
	parts := strings.Split(hotkeyStr, "+")
	var mods uint32
	var key hotkey.Key
	keyMap := map[string]hotkey.Key{
		"F1": hotkey.KeyF1, "F2": hotkey.KeyF2, "F3": hotkey.KeyF3, "F4": hotkey.KeyF4,
		"F5": hotkey.KeyF5, "F6": hotkey.KeyF6, "F7": hotkey.KeyF7, "F8": hotkey.KeyF8,
		"F9": hotkey.KeyF9, "F10": hotkey.KeyF10, "F11": hotkey.KeyF11, "F12": hotkey.KeyF12,
		"PAUSE": hotkey.Key(19),
	}
	for i := 0; i < 26; i++ {
		char := string(rune('A' + i))
		keyMap[char] = hotkey.Key(0x41 + i)
	}
	for i, part := range parts {
		part = strings.TrimSpace(strings.ToUpper(part))
		log.Printf("Processing hotkey part: %s (index: %d)", part, i)
		if i == len(parts)-1 {
			if k, ok := keyMap[part]; ok {
				key = k
				log.Printf("Found key: %s -> %d", part, key)
			} else {
				log.Printf("Unknown key: %s", part)
				return 0, 0, fmt.Errorf("unknown key: %s", part)
			}
		} else {
			switch part {
			// ИСПРАВЛЕНИЕ: Добавлено явное приведение типа к uint32
			case "CTRL":
				mods |= uint32(hotkey.ModCtrl)
				log.Printf("Added CTRL modifier: %d", mods)
			case "SHIFT":
				mods |= uint32(hotkey.ModShift)
				log.Printf("Added SHIFT modifier: %d", mods)
			case "ALT":
				mods |= uint32(hotkey.ModAlt)
				log.Printf("Added ALT modifier: %d", mods)
			case "WIN":
				mods |= uint32(hotkey.ModWin)
				log.Printf("Added WIN modifier: %d", mods)
			default:
				log.Printf("Unknown modifier: %s", part)
				return 0, 0, fmt.Errorf("unknown modifier: %s", part)
			}
		}
	}
	if key == 0 {
		log.Printf("Key not specified in hotkey: %s", hotkeyStr)
		return 0, 0, fmt.Errorf("key not specified in hotkey")
	}
	log.Printf("Parsing completed successfully: modifiers=%d, key=%d", mods|MOD_NOREPEAT, key)
	return mods | MOD_NOREPEAT, key, nil
}

// ==========================================================
// AUTO-SAVE SCREENSHOTS
// ==========================================================

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

type winGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	screenshotEventCh   = make(chan struct{}, 4)
	lastScreenshotHash  [32]byte
	autoSaveScreenshots atomic.Bool
)

func startScreenshotWatcher() {
	go screenshotWorker()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInstance, _, _ := getModuleHandle.Call(0)
	className, _ := syscall.UTF16PtrFromString("ClipGenClipboardWatcher")

	wndProc := syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
		if msg == WM_CLIPBOARDUPDATE {
			select {
			case screenshotEventCh <- struct{}{}:
			default:
			}
			return 0
		}
		r, _, _ := defWindowProc.Call(hwnd, msg, wParam, lParam)
		return r
	})

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   wndProc,
		hInstance:     hInstance,
		lpszClassName: className,
	}
	registerClassEx.Call(uintptr(unsafe.Pointer(&wc)))

	hwndMessage := ^uintptr(2) // HWND_MESSAGE (-3)
	hwnd, _, _ := createWindowEx.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0,
		hwndMessage, 0, hInstance, 0,
	)
	if hwnd == 0 {
		log.Println("WARNING: не удалось создать окно для отслеживания скриншотов")
		return
	}

	r, _, _ := addClipboardFormatListener.Call(hwnd)
	if r == 0 {
		log.Println("WARNING: не удалось зарегистрировать AddClipboardFormatListener")
		return
	}

	var msg winMsg
	for {
		ret, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func screenshotWorker() {
	defer recoverAndLog("screenshotWorker")
	for range screenshotEventCh {
		handleClipboardScreenshot()
	}
}

func isClipboardScreenshot() bool {
	// 1. Получаем владельца буфера обмена
	ownerHwnd, _, _ := getClipboardOwner.Call()
	var pid uint32
	var exeName string
	if ownerHwnd != 0 {
		getWindowThreadProcessId.Call(ownerHwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == uint32(os.Getpid()) {
			return false
		}
		exeName = strings.ToLower(getProcessExeName(pid))
	}

	// 2. Проверяем форматы в буфере
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ok, err := tryOpenClipboard()
	if !ok {
		log.Printf("WARNING: проверка буфера для скриншота: %v", err)
		return false
	}
	defer closeClipboard.Call()

	hasImage := false
	forbidden := ""
	format := uint32(0)
	var nameBuf [128]uint16
	for {
		res, _, _ := enumClipboardFormats.Call(uintptr(format))
		format = uint32(res)
		if format == 0 {
			break
		}
		switch format {
		case CF_BITMAP, CF_DIB, CF_DIBV5:
			hasImage = true
		case CF_HDROP:
			forbidden = "CF_HDROP"
		default:
			if format >= 0xC000 {
				n, _, _ := getClipboardFormatName.Call(uintptr(format), uintptr(unsafe.Pointer(&nameBuf[0])), uintptr(len(nameBuf)))
				if n > 0 {
					switch name := syscall.UTF16ToString(nameBuf[:n]); name {
					case "PNG":
						hasImage = true
					case "HTML Format", "Rich Text Format":
						forbidden = name
					}
				}
			}
		}
	}

	if !hasImage {
		return false
	}
	if forbidden != "" {
		log.Printf("Скриншот пропущен (формат: %s, владелец: %q)", forbidden, exeName)
		return false
	}
	if ownerHwnd != 0 {
		switch exeName {
		case "snippingtool.exe", "screenclippinghost.exe", "shellexperiencehost.exe", "svchost.exe":
			return true
		default:
			log.Printf("Скриншот пропущен (владелец: %q, pid: %d)", exeName, pid)
			return false
		}
	}
	return true
}

func getProcessExeName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	hProc, _, _ := openProcess.Call(PROCESS_QUERY_LIMITED_INFORMATION, 0, uintptr(pid))
	if hProc == 0 {
		return ""
	}
	defer closeHandle.Call(hProc)

	var buf [512]uint16
	size := uint32(len(buf))
	r, _, _ := queryFullProcessImageName.Call(hProc, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if r == 0 || size == 0 {
		return ""
	}
	return filepath.Base(syscall.UTF16ToString(buf[:size]))
}

func handleClipboardScreenshot() {
	if !autoSaveScreenshots.Load() {
		return
	}
	if suppressScreenshotCount.Load() > 0 {
		return
	}
	if !isClipboardScreenshot() {
		return
	}

	imageBytes := clipboard.Read(clipboard.FmtImage)
	if len(imageBytes) == 0 {
		imageBytes, _ = getClipboardImageViaAPI()
	}
	if len(imageBytes) == 0 {
		return
	}

	sum := sha256.Sum256(imageBytes)
	if sum == lastScreenshotHash {
		return
	}

	img, _, err := image.Decode(bytes.NewReader(imageBytes))
	if err != nil {
		return
	}
	lastScreenshotHash = sum

	// Сжимаем в памяти в PNG (без потерь) и JPG (для фото), выбираем оптимальный вариант
	var pngBuf, jpgBuf bytes.Buffer
	pngErr := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&pngBuf, img)
	jpgErr := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 75})

	var ext string
	var outBytes []byte
	if pngErr == nil && jpgErr == nil {
		if pngBuf.Len() > 150*1024 && pngBuf.Len() > jpgBuf.Len()*3 {
			ext = ".jpg"
			outBytes = jpgBuf.Bytes()
		} else {
			ext = ".png"
			outBytes = pngBuf.Bytes()
		}
	} else if pngErr == nil {
		ext = ".png"
		outBytes = pngBuf.Bytes()
	} else if jpgErr == nil {
		ext = ".jpg"
		outBytes = jpgBuf.Bytes()
	} else {
		return
	}

	dir, err := getDownloadsDir()
	if err != nil {
		log.Printf("WARNING: не удалось определить папку Загрузки: %v", err)
		return
	}

	baseName := "screenshot_" + time.Now().Format("2006-01-02_15-04-05")
	outPath := filepath.Join(dir, baseName+ext)
	for i := 1; ; i++ {
		if _, statErr := os.Stat(outPath); os.IsNotExist(statErr) {
			break
		}
		outPath = filepath.Join(dir, fmt.Sprintf("%s_%d%s", baseName, i, ext))
	}

	if err := os.WriteFile(outPath, outBytes, 0644); err != nil {
		log.Printf("WARNING: ошибка сохранения скриншота %s: %v", outPath, err)
		return
	}
	log.Printf("Скриншот сохранен: %s (%d КБ)", outPath, len(outBytes)/1024)
}

func getDownloadsDir() (string, error) {
	// FOLDERID_Downloads = {374DE290-123F-4565-9164-39C4925E467B}
	folderID := winGUID{0x374DE290, 0x123F, 0x4565, [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}}
	var pszPath *uint16
	hr, _, _ := shGetKnownFolderPath.Call(
		uintptr(unsafe.Pointer(&folderID)),
		0,
		0,
		uintptr(unsafe.Pointer(&pszPath)),
	)
	if hr == 0 && pszPath != nil {
		defer coTaskMemFree.Call(uintptr(unsafe.Pointer(pszPath)))
		slice := unsafe.Slice(pszPath, 32768)
		path := syscall.UTF16ToString(slice)
		if path != "" {
			return path, nil
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Downloads"), nil
}
