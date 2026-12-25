# Say how large NVIDIA's shader cache may get, for every program on the box, and
# how full it is. Keep this file ASCII: Windows PowerShell 5.1 reads BOM-less
# scripts as ANSI.
#
#   nvidia-shader-cache.ps1 [-Megabytes 5120 | -Default]
#
# -Megabytes sets the limit, -Default goes back to the driver's own. It is
# "Shader Cache Size" of the NVIDIA Control Panel (Manage 3D settings, Global).
# A program that is already running keeps the limit it started with.
param(
    [long]$Megabytes = -1,
    [switch]$Default
)
$ErrorActionPreference = 'Stop'
Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;

// NVAPI's driver settings (DRS): nvapi64.dll exports one function, which gives
// the others by their numbers.
public static class ShaderCacheSize
{
    [DllImport("nvapi64.dll", EntryPoint = "nvapi_QueryInterface", CallingConvention = CallingConvention.Cdecl)]
    static extern IntPtr Query(uint id);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int Initialize();
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int Create(out IntPtr session);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int OnSession(IntPtr session);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int BaseProfile(IntPtr session, out IntPtr profile);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int Get(IntPtr session, IntPtr profile, uint id, IntPtr setting);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int Set(IntPtr session, IntPtr profile, IntPtr setting);
    [UnmanagedFunctionPointer(CallingConvention.Cdecl)] delegate int Delete(IntPtr session, IntPtr profile, uint id);

    const uint MaxSize = 0x00AC8497; // PS_SHADERDISKCACHE_MAX_SIZE_ID, megabytes
    const int NotSet = -160;         // NVAPI_SETTING_NOT_FOUND
    // NVDRS_SETTING_V1: version, name, id, type, location, two flags, then the
    // predefined and the current value, 4100 bytes each.
    const int Size = 12320, IdAt = 4100, CurrentAt = 8220;

    static T Call<T>(uint id) where T : class
    {
        IntPtr at = Query(id);
        if (at == IntPtr.Zero) throw new Exception("NVAPI has no function " + id.ToString("x8"));
        return Marshal.GetDelegateForFunctionPointer(at, typeof(T)) as T;
    }

    static void Check(int status, string what)
    {
        if (status != 0) throw new Exception(what + " failed with NVAPI status " + status);
    }

    static void Clear(IntPtr setting)
    {
        Marshal.Copy(new byte[Size], 0, setting, Size);
        Marshal.WriteInt32(setting, 0, Size | (1 << 16));
    }

    public static string Run(long megabytes, bool reset)
    {
        Check(Call<Initialize>(0x0150E828)(), "NvAPI_Initialize");
        IntPtr session, profile;
        Check(Call<Create>(0x0694D52E)(out session), "NvAPI_DRS_CreateSession");
        IntPtr setting = Marshal.AllocHGlobal(Size);
        try
        {
            Check(Call<OnSession>(0x375DBD6B)(session), "NvAPI_DRS_LoadSettings");
            Check(Call<BaseProfile>(0xDA8466A0)(session, out profile), "NvAPI_DRS_GetBaseProfile");
            if (megabytes >= 0)
            {
                Clear(setting);
                Marshal.WriteInt32(setting, IdAt, unchecked((int)MaxSize));
                Marshal.WriteInt32(setting, CurrentAt, unchecked((int)(uint)megabytes));
                Check(Call<Set>(0x577DD202)(session, profile, setting), "NvAPI_DRS_SetSetting");
            }
            else if (reset)
            {
                int status = Call<Delete>(0xE4A26362)(session, profile, MaxSize);
                if (status != NotSet) Check(status, "NvAPI_DRS_DeleteProfileSetting");
            }
            if (megabytes >= 0 || reset)
            {
                Check(Call<OnSession>(0xFCBC7E14)(session), "NvAPI_DRS_SaveSettings");
            }
            Clear(setting);
            int got = Call<Get>(0x73BF8338)(session, profile, MaxSize, setting);
            if (got == NotSet) return "the driver's own";
            Check(got, "NvAPI_DRS_GetSetting");
            return (uint)Marshal.ReadInt32(setting, CurrentAt) + " MB";
        }
        finally
        {
            Marshal.FreeHGlobal(setting);
            Call<OnSession>(0xDAD9CFF8)(session);
        }
    }
}
'@
"Limit: " + [ShaderCacheSize]::Run($Megabytes, $Default)
$cache = Join-Path $env:LOCALAPPDATA 'NVIDIA\GLCache'
$files = Get-ChildItem $cache -Recurse -File
"{0}: {1:n1} MB, last written {2:yyyy-MM-dd HH:mm}" -f $cache, (($files | Measure-Object Length -Sum).Sum / 1MB), ($files | Sort-Object LastWriteTime | Select-Object -Last 1).LastWriteTime
"C: has {0:n0} GB free" -f ((Get-PSDrive C).Free / 1GB)
