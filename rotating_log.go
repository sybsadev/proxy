package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const logBackups = 3

// rotatingLog реализует io.Writer, поэтому slog может писать прямо в него.
type rotatingLog struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	file     *os.File
	size     int64
}

func openRotatingLog(path string, maxBytes int64) (*rotatingLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	log := &rotatingLog{path: path, maxBytes: maxBytes}
	return log, log.open()
}

func (l *rotatingLog) open() error {
	// После перезапуска дописываем в текущий файл и учитываем его размер.
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	l.file, l.size = file, info.Size()
	return nil
}

func (l *rotatingLog) Write(record []byte) (n int, err error) {
	// Запросы обрабатываются параллельно. Запись и ротация идут по очереди.
	l.mu.Lock()
	defer l.mu.Unlock()
	defer func() {
		// slog не возвращает ошибку записи вызывающему коду.
		// При проблеме с файлом отправляем событие в stderr.
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка записи в %s: %v\n", l.path, err)
			os.Stderr.Write(record)
		}
	}()

	if l.file == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	// Переносим файл перед записью, чтобы не делить JSON-строку между файлами.
	if l.size > 0 && l.size+int64(len(record)) > l.maxBytes {
		if err := l.rotate(); err != nil {
			return 0, err
		}
	}
	n, err = l.file.Write(record)
	l.size += int64(n)
	return n, err
}

func (l *rotatingLog) rotate() error {
	// Закрываем активный файл перед переименованием, в том числе на Windows.
	err := l.file.Close()
	l.file = nil
	if err != nil {
		return err
	}

	// .2 становится .3, .1 становится .2, активный файл становится .1.
	for index := logBackups; index > 1; index-- {
		source := fmt.Sprintf("%s.%d", l.path, index-1)
		destination := fmt.Sprintf("%s.%d", l.path, index)
		if err := os.Rename(source, destination); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return err
	}
	return l.open()
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
