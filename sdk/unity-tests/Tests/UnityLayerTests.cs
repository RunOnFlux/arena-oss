using UnityEngine;

namespace FluxArena.Tests;

/// <summary>The Unity layer against the stand-ins of ../Engine: its logic, and no proof that it works in Unity.</summary>
public class UnityLayerTests
{
    [Fact]
    public Task PlayerPrefsStorageGoesBackToTheMainThread() => MainThread.Run(async _ =>
    {
        PlayerPrefs.StubReset();
        var storage = new PlayerPrefsStorage();
        await Task.Run(async () =>
        {
            Assert.Null(await storage.Get("k"));
            await storage.Set("k", "v");
            Assert.Equal("v", await storage.Get("k"));
        });
        Assert.Equal("v", PlayerPrefs.GetString("k"));
        await storage.Remove("k");
        Assert.Null(await Task.Run(() => storage.Get("k")));
    });

    [Fact]
    public async Task PlayerPrefsStorageIsMadeOnTheMainThreadOnly() =>
        await Task.Run(() => Assert.Throws<InvalidOperationException>(() => new PlayerPrefsStorage()));
}
