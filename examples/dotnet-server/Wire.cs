using System.Net;
using System.Net.Sockets;
using System.Text.Json;
using System.Text.Json.Serialization;

namespace EchoServer;

/// <summary>One datagram of the players' protocol: the echo game's (examples/echo-game/wire), so its test client plays here
/// too. It is this example's own: the contract says nothing about how players talk to a game.</summary>
public sealed record Message(string Type, string? MatchId = null, string? PlayerId = null, string? Seat = null, string? Reason = null, string? Data = null)
{
    static readonly JsonSerializerOptions Json = new(JsonSerializerDefaults.Web) { DefaultIgnoreCondition = JsonIgnoreCondition.WhenWritingNull };

    public static Message? Decode(byte[] datagram)
    {
        try { return JsonSerializer.Deserialize<Message>(datagram, Json); }
        catch (JsonException) { return null; } // not ours
    }

    public void Send(UdpClient from, IPEndPoint to)
    {
        try { from.Send(JsonSerializer.SerializeToUtf8Bytes(this, Json), to); }
        catch (SocketException) { } // UDP: a player who is gone hears nothing
    }
}
