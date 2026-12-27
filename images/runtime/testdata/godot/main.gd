# Godot's multiplayer server on the first of ARENA_PORTS, an HTTP call to the agent, a physics body and a saved file; then one
# JSON object.
extends Node

func _ready() -> void:
	var peer := ENetMultiplayerPeer.new()
	var port := int(OS.get_environment("ARENA_PORTS").get_slice(",", 0))
	var listening := peer.create_server(port, 32) == OK
	multiplayer.multiplayer_peer = peer

	var http := HTTPRequest.new()
	add_child(http)
	http.request(OS.get_environment("AGENT_URL") + "/v1/slot")
	var answer: Array = await http.request_completed

	var from: float = $Ball.position.y
	await get_tree().create_timer(2.0).timeout
	var save := FileAccess.open("user://save.txt", FileAccess.WRITE)
	save.store_string("saved")
	save.close()
	print(JSON.stringify({"listening": listening, "agent": answer[0] == HTTPRequest.RESULT_SUCCESS, "fell": $Ball.position.y < from,
		"saved": FileAccess.file_exists("user://save.txt"), "threads": OS.get_processor_count() > 0}))
