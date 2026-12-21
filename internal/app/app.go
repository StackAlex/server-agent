// internal/app/app.go

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"server-agent/internal/agent"
	"server-agent/internal/config"
	"server-agent/internal/docker"
	"server-agent/internal/monitor"
	"server-agent/internal/websocket"
	"server-agent/protocol"
)

type App struct {
	Config          *config.Config
	TerminalManager *agent.TerminalManager
}

func New() (*App, error) {
	cfg, err := config.Load("configs/config.yaml")
	if err != nil {
		return nil, err
	}

	if cfg.Agent.UUID == "" {
		return nil, fmt.Errorf("agent UUID is required in config")
	}

	return &App{Config: cfg, TerminalManager: agent.NewTerminalManager()}, nil
}

func (a *App) Run(ctx context.Context) error {
	log.Println("Server Agent started")
	log.Println("Panel URL:", a.Config.Panel.URL)
	log.Println("Agent ID:", a.Config.Agent.UUID)
	monitor.StartNetworkMonitor(ctx)

	for {
		select {
		case <-ctx.Done():
			log.Println("Stopping Server Agent")
			return nil

		default:
		}

		// Создаём новый WebSocket client для каждого подключения.
		client := websocket.New(a.Config.Panel.URL)

		log.Println("Connecting to panel...")

		if err := client.Connect(ctx); err != nil {
			log.Printf("Connect failed: %v", err)

			select {
			case <-ctx.Done():
				return nil

			case <-time.After(5 * time.Second):
				continue
			}
		}

		log.Println("Connected to panel")

		// ============================================
		// AUTH
		// ============================================

		payloadData := map[string]any{
			"type":       "agent",
			"agent_id":   a.Config.Agent.UUID,
			"agent_name": a.Config.Agent.Name,
			"token":      a.Config.Panel.Token,
		}

		payloadBytes, err := json.Marshal(payloadData)
		if err != nil {
			log.Printf("Failed to marshal auth payload: %v", err)
			client.Close()

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
				continue
			}
		}

		err = client.Send(protocol.Message{
			Type:    "auth",
			Payload: payloadBytes,
		})

		if err != nil {
			log.Printf("Failed to send auth message: %v", err)
			client.Close()

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(5 * time.Second):
				continue
			}
		}

		log.Println("Auth message sent")

		// ============================================
		// RUN CONNECTION
		// ============================================

		connectionCtx, cancel := context.WithCancel(ctx)

		done := make(chan struct{}, 2)

		go func() {
			a.loop(connectionCtx, client)
			done <- struct{}{}
		}()

		go func() {
			a.readLoop(
				connectionCtx,
				client,
				a.TerminalManager,
			)
			done <- struct{}{}
		}()

		// Ждём завершения одного из циклов.
		// Если WebSocket умер — один из них вернётся.
		select {
		case <-ctx.Done():
			cancel()
			client.Close()

			return nil

		case <-done:
			log.Println("Panel connection lost")
			cancel()
			client.Close()
		}

		cancel()
		client.Close()

		log.Println("Disconnected from panel")
		log.Println("Reconnecting in 5 seconds...")

		select {
		case <-ctx.Done():
			return nil

		case <-time.After(5 * time.Second):
		}
	}
}

func (a *App) loop(ctx context.Context, client *websocket.Client) {
	ticker := time.NewTicker(time.Duration(a.Config.Monitor.Interval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			stats, err := monitor.Collect()
			if err != nil {
				log.Printf("collect metrics failed: %v", err)
				continue
			}

			payload, mErr := json.Marshal(map[string]any{
				"agent_id": a.Config.Agent.UUID,
				"stats":    stats,
			})
			if mErr != nil {
				log.Printf("marshal stats failed: %v", mErr)
				continue
			}

			msg := protocol.Message{
				Type:    "stats",
				Payload: payload,
			}

			if sErr := client.Send(msg); sErr != nil {
				log.Printf("send stats failed: %v", sErr)
				// соединение разорвано — можно выйти, переподключение лучше делать снаружи
				return
			}
		}
	}
}

func (a *App) readLoop(
	ctx context.Context,
	client *websocket.Client,
	terminalManager *agent.TerminalManager,
) {
	for {
		select {
		case <-ctx.Done():
			return

		default:
			data, err := client.Read()
			if err != nil {
				log.Printf("read failed: %v", err)
				return
			}

			var msg protocol.Message

			if err := json.Unmarshal(data, &msg); err != nil {
				log.Printf("unmarshal message failed: %v", err)
				continue
			}

			log.Printf("received message: type=%s", msg.Type)

			switch msg.Type {

			case "auth:success":
				var payload struct {
					AgentID string `json:"agent_id"`
				}

				if err := json.Unmarshal(msg.Payload, &payload); err != nil {
					log.Printf("auth_ok payload error: %v", err)
					continue
				}

				log.Printf(
					"Authentication successful! Agent ID: %s",
					payload.AgentID,
				)

			case "auth:error":
				log.Printf("AUTH ERROR: %+v", msg)

			case "command.run":
				log.Printf("Command received: %s", string(msg.Payload))

			case "terminal:open":
				var payload protocol.TerminalOpenPayload

				if err := protocol.Decode(msg.Payload, &payload); err != nil {
					log.Printf("terminal:open payload error: %v", err)
					continue
				}

				if payload.Cols <= 0 {
					payload.Cols = 120
				}

				if payload.Rows <= 0 {
					payload.Rows = 30
				}

				if err := terminalManager.Open(
					client,
					msg.RequestID,
					payload.Cols,
					payload.Rows,
					payload.ContainerName,
					payload.Mode,
				); err != nil {
					log.Printf("terminal open failed: %v", err)
				}

			case "terminal:input":
				var payload struct {
					SessionID string `json:"session_id"`
					Data      string `json:"data"`
				}

				if err := protocol.Decode(msg.Payload, &payload); err != nil {
					log.Printf("terminal:input payload error: %v", err)
					continue
				}

				if err := terminalManager.Input(
					payload.SessionID,
					payload.Data,
				); err != nil {
					log.Printf("terminal input failed: %v", err)
				}

			case "terminal:resize":
				var payload struct {
					SessionID string `json:"session_id"`
					Cols      int    `json:"cols"`
					Rows      int    `json:"rows"`
				}

				if err := protocol.Decode(msg.Payload, &payload); err != nil {
					log.Printf("terminal:resize payload error: %v", err)
					continue
				}

				if err := terminalManager.Resize(
					payload.SessionID,
					payload.Cols,
					payload.Rows,
				); err != nil {
					log.Printf("terminal resize failed: %v", err)
				}

			case "terminal:close":
				var payload struct {
					SessionID string `json:"session_id"`
					Reason    string `json:"reason"`
				}

				if err := protocol.Decode(msg.Payload, &payload); err != nil {
					log.Printf("terminal:close payload error: %v", err)
					continue
				}

				terminalManager.Close(
					client,
					payload.SessionID,
					payload.Reason,
				)

			case "docker:containers":
				log.Println("Docker containers request received")

				containers, err := docker.GetContainers(
					a.Config.Docker.ProjectDir,
				)

				if err != nil {
					log.Printf(
						"get docker containers failed: %v",
						err,
					)

					if err := client.Send(protocol.Message{
						Type:      "docker:containers:error",
						RequestID: msg.RequestID,
						Payload: mustJSON(map[string]any{
							"error": err.Error(),
						}),
					}); err != nil {
						log.Printf(
							"send docker containers error failed: %v",
							err,
						)
					}

					continue
				}

				if err := client.Send(protocol.Message{
					Type:      "docker:containers:result",
					RequestID: msg.RequestID,
					Payload: mustJSON(map[string]any{
						"containers": containers,
					}),
				}); err != nil {
					log.Printf(
						"send docker containers result failed: %v",
						err,
					)
				}

			case "docker:container:create", "docker:container:start", "docker:container:stop", "docker:container:restart", "docker:container:remove":
				a.handleDockerCommand(client, msg)

			case "docker:registry:login":
				a.handleRegistryLogin(client, msg)

			case "docker:image:pull":
				a.handleImagePull(client, msg)

			default:
				log.Printf("Unknown message type: %s", msg.Type)
			}
		}
	}
}

func (a *App) handleDockerCommand(client *websocket.Client, msg protocol.Message) {
	var payload struct {
		docker.CreateRequest
	}
	if err := protocol.Decode(msg.Payload, &payload); err != nil {
		a.sendDockerError(client, msg, err)
		return
	}

	var err error
	var container docker.Container
	switch msg.Type {
	case "docker:container:create":
		container, err = docker.CreateContainer(a.Config.Docker.ProjectDir, payload.CreateRequest)
	case "docker:container:start":
		err = docker.StartContainer(a.Config.Docker.ProjectDir, payload.CreateRequest.ProjectPath)
	case "docker:container:stop":
		err = docker.StopContainer(a.Config.Docker.ProjectDir, payload.CreateRequest.ProjectPath)
	case "docker:container:restart":
		err = docker.RestartContainer(a.Config.Docker.ProjectDir, payload.CreateRequest.ProjectPath)
	case "docker:container:remove":
		err = docker.RemoveContainer(a.Config.Docker.ProjectDir, payload.CreateRequest.ProjectPath)
	}
	if err != nil {
		a.sendDockerError(client, msg, err)
		return
	}

	response := map[string]any{
		"container_id": payload.ContainerID,
		"status":       "success",
		"action":       strings.TrimPrefix(msg.Type, "docker:container:"),
	}
	if msg.Type == "docker:container:create" {
		response["docker_id"] = container.ID
		response["state"] = container.State
		response["status"] = container.Status
	}
	_ = client.Send(protocol.Message{Type: "docker:container:result", RequestID: msg.RequestID, Payload: mustJSON(response)})
}

func (a *App) sendDockerError(client *websocket.Client, msg protocol.Message, err error) {
	_ = client.Send(protocol.Message{
		Type: "docker:container:error", RequestID: msg.RequestID,
		Payload: mustJSON(map[string]any{"container_id": dockerContainerID(msg.Payload), "error": err.Error()}),
	})
}

func (a *App) handleRegistryLogin(client *websocket.Client, msg protocol.Message) {
	var payload struct {
		RegistryID int    `json:"registry_id"`
		Registry   string `json:"registry"`
		Username   string `json:"username"`
		Token      string `json:"token"`
	}
	if err := protocol.Decode(msg.Payload, &payload); err != nil {
		return
	}
	err := docker.RegistryLogin(payload.Registry, payload.Username, payload.Token)
	typ := "docker:registry:login:result"
	result := map[string]any{"registry_id": payload.RegistryID, "success": err == nil}
	if err != nil {
		typ = "docker:registry:login:error"
		result["error"] = err.Error()
	}
	_ = client.Send(protocol.Message{Type: typ, RequestID: msg.RequestID, Payload: mustJSON(result)})
}

func (a *App) handleImagePull(client *websocket.Client, msg protocol.Message) {
	var payload struct {
		ImageID int    `json:"image_id"`
		Image   string `json:"image"`
	}
	if err := protocol.Decode(msg.Payload, &payload); err != nil {
		return
	}
	err := docker.PullImage(payload.Image)
	typ := "docker:image:pull:result"
	result := map[string]any{"image_id": payload.ImageID, "image": payload.Image, "status": "downloaded"}
	if err != nil {
		typ = "docker:image:pull:error"
		result["error"] = err.Error()
	}
	_ = client.Send(protocol.Message{Type: typ, RequestID: msg.RequestID, Payload: mustJSON(result)})
}

func dockerContainerID(data []byte) int {
	var payload struct {
		ContainerID int `json:"container_id"`
	}
	_ = protocol.Decode(data, &payload)
	return payload.ContainerID
}
func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":"failed to marshal response"}`)
	}

	return data
}
