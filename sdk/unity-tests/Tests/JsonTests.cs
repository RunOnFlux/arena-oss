using System.Globalization;

namespace FluxArena.Tests;

public class JsonTests
{
    [Fact]
    public void WhatIsReadIsWrittenBackUnchanged()
    {
        const string text = """{"a":[1,-2.50,3e2,true,false,null,[],{}],"é\"\\\n\t\u0001":"😀","big":12345678901234567890}""";
        var v = JsonValue.Parse(" " + text.Replace(",", " ,\r\n") + " ");
        Assert.Equal(text, v.ToString());
        Assert.Equal(-2.5, v["a"].Items[1].Number);
        Assert.Equal("/é", JsonValue.Parse("\"\\/\\u00e9\"").Text);
    }

    [Fact]
    public void AMissingFieldIsAValueThatDoesNotExist()
    {
        var v = JsonValue.Parse("""{"n":null,"s":"x"}""");
        Assert.False(v["n"].Exists);
        Assert.False(v["gone"]["further"].Exists);
        Assert.Null(v["s"].Number);
        Assert.Empty(v["s"].Items);
    }

    [Theory]
    [InlineData("")]
    [InlineData("{")]
    [InlineData("{\"a\"}")]
    [InlineData("[1,]")]
    [InlineData("01")]
    [InlineData("1.")]
    [InlineData("-")]
    [InlineData("1e999")]
    [InlineData("\"a")]
    [InlineData("\"\\x\"")]
    [InlineData("\"\\u12")]
    [InlineData("\"a\nb\"")]
    [InlineData("tru")]
    [InlineData("{} x")]
    public void WhatIsNoJsonIsAFormatException(string text) => Assert.Throws<FormatException>(() => JsonValue.Parse(text));

    [Fact]
    public void ADeepTextIsRefusedAndDoesNotEndTheProgram() =>
        Assert.Throws<FormatException>(() => JsonValue.Parse(new string('[', 1_000_000)));

    [Fact]
    public void NumbersAreWrittenTheSameInEveryLanguage()
    {
        var before = CultureInfo.CurrentCulture;
        CultureInfo.CurrentCulture = new CultureInfo("de-DE");
        try
        {
            Assert.Equal("[1.5,0.1,-7,1.25]", JsonValue.Write(new object[] { 1.5, 0.1f, -7, 1.25m }));
            Assert.Equal(1.5, JsonValue.Parse("1.5").Number);
        }
        finally
        {
            CultureInfo.CurrentCulture = before;
        }
        Assert.Throws<ArgumentException>(() => JsonValue.Write(double.NaN));
        Assert.Throws<ArgumentException>(() => JsonValue.Write(new Dictionary<string, object> { ["at"] = new Version(1, 0) }));
    }
}
