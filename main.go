package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
)

// Server хранит зависимости нашего приложения.
// Методы с получателем (s *Server) имеют доступ к этим полям через s.
type Server struct {
	logger *slog.Logger
	mux    *http.ServeMux
}

func NewServer(logger *slog.Logger) (*Server, error) {
	s := &Server{
		logger: logger,
		mux:    http.NewServeMux(), // Пока маршрутизатор пуст.
	}

	// Одна строка таблицы описывает один проксируемый префикс.
	// prefix — путь, с которым клиент обращается к нашему серверу.
	// upstream — адрес сервиса и базовый путь, куда уйдёт запрос.
	routes := []struct {
		prefix   string
		upstream string
	}{
		{"/api/users", "http://localhost:9001/users"},
		{"/api/orders", "http://localhost:9002/orders"},
		{"/api/files", "http://localhost:9003/files"},
	}

	// Для каждой строки создаём прокси и регистрируем его в маршрутизаторе.
	// Этот цикл выполняется один раз при запуске программы.
	for _, route := range routes {
		if err := s.mountProxy(route.prefix, route.upstream); err != nil {
			return nil, fmt.Errorf("маршрут %s: %w", route.prefix, err)
		}
	}

	return s, nil
}

// mountProxy настраивает один проксируемый маршрут.
// Например, prefix = "/api/orders", address = "http://localhost:9002/orders".
func (s *Server) mountProxy(prefix, address string) error {
	target, err := url.Parse(address)
	if err != nil {
		return err
	}

	// Чтобы отправить запрос по сети, нам нужны схема HTTP(S) и имя хоста.
	if (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return fmt.Errorf("ожидался абсолютный HTTP(S) URL, получено %q", address)
	}

	// Создаём один ReverseProxy для этого маршрута.
	// Он отправляет запрос сервису и передаёт ответ обратно клиенту.
	// Метод, тело и обычные заголовки запроса переносит сам ReverseProxy.
	proxy := &httputil.ReverseProxy{
		// Rewrite вызывается для каждого запроса перед отправкой сервису.
		// req.In — входящий запрос, req.Out — исходящий запрос к сервису.
		Rewrite: func(req *httputil.ProxyRequest) {
			// Устанавливаем схему и хост сервиса. Базовый путь сервиса
			// соединяется с остатком пути запроса: "/orders" + "/42".
			req.SetURL(target)

			// Добавляем X-Forwarded-For, X-Forwarded-Host и
			// X-Forwarded-Proto, чтобы сервис получил сведения
			// об исходном клиенте, хосте и протоколе.
			req.SetXForwarded()
		},
	}

	// StripPrefix создаёт обёртку над proxy. Когда её вызовут,
	// она уберёт "/api/orders" из "/api/orders/42" и передаст
	// прокси путь "/42". Query-параметры при этом сохраняются.
	//
	// Создаём обёртку здесь, один раз при регистрации маршрута.
	upstreamHandler := http.StripPrefix(prefix, proxy)

	// Маршрутизатор передаёт обработчику два аргумента: w и r.
	// Эта функция сохраняет доступ к upstreamHandler, поэтому может
	// передать его третьим аргументом в именованный метод proxyRequest.
	// http.HandlerFunc превращает обычную функцию в http.Handler.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyRequest(w, r, prefix, upstreamHandler)
	})

	// Первая регистрация принимает точный путь "/api/orders".
	// Вторая принимает "/api/orders/" и вложенные пути вроде "/api/orders/42".
	// Обе используют один обработчик. В шаблонах опущен HTTP-метод,
	// поэтому они принимают GET, POST, PUT, DELETE и другие методы.
	s.mux.Handle(prefix, handler)
	s.mux.Handle(prefix+"/", handler)

	return nil
}

// proxyRequest — именованный метод, который вызывается на каждый запрос.
// w позволяет записать ответ клиенту, r содержит входящий запрос,
// upstream — подготовленный обработчик StripPrefix → ReverseProxy.
func (s *Server) proxyRequest(
	w http.ResponseWriter,
	r *http.Request,
	route string,
	upstream http.Handler,
) {
	attrs := []slog.Attr{
		slog.String("route", route),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
	}

	var preview requestBodyPreview
	hasBody := r.Body != nil && r.Body != http.NoBody
	if hasBody {
		// Копируем запрос перед заменой Body. TeeReader сохраняет фрагмент
		// параллельно с чтением прокси, а Close по-прежнему закрывает исходное тело.
		r = r.WithContext(r.Context())
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(r.Body, &preview), r.Body}
	}

	upstream.ServeHTTP(w, r)
	if hasBody {
		body, truncated := preview.snapshot()
		attrs = append(attrs, slog.String("body", body), slog.Bool("body_truncated", truncated))
	}
	s.logger.LogAttrs(r.Context(), slog.LevelInfo, "Проксировали запрос", attrs...)
}

const maxLoggedBodyBytes = 4 * 1024

type requestBodyPreview struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
}

// Write вызывается TeeReader при чтении тела. Лишние байты отбрасываются
// только для лога, поэтому возвращаем полную длину входного фрагмента.
func (p *requestBodyPreview) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n := min(len(data), maxLoggedBodyBytes-len(p.data))
	p.data = append(p.data, data[:n]...)
	p.truncated = p.truncated || n < len(data)
	return len(data), nil
}

func (p *requestBodyPreview) snapshot() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return string(p.data), p.truncated
}

func main() {
	os.Exit(run())
}

func run() int {
	// Путь считается от рабочей папки процесса, например E:\Go\smth.
	const logPath = "logs/proxy.jsonl"
	logFile, err := openRotatingLog(logPath, 10*1024*1024)
	if err != nil {
		slog.Error("Не удалось открыть файл логов", "err", err)
		return 1
	}
	defer func() {
		if err := logFile.Close(); err != nil {
			slog.Error("Не удалось закрыть файл логов", "err", err)
		}
	}()

	// slog записывает одно событие на строку. Все маршруты используют этот логгер.
	logger := slog.New(slog.NewJSONHandler(logFile, nil)).With("service", "reverse-proxy")

	server, err := NewServer(logger)
	if err != nil {
		logger.Error("Ошибка конфигурации", "err", err)
		return 1
	}

	const addr = ":8080"
	logger.Info("Запускаем HTTP-сервер", "addr", addr)
	if err := http.ListenAndServe(addr, server.mux); err != nil {
		logger.Error("Ошибка HTTP-сервера", "err", err)
		return 1
	}
	return 0
}
